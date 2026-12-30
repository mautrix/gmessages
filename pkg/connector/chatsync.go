// mautrix-gmessages - A Matrix-Google Messages puppeting bridge.
// Copyright (C) 2024 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exerrors"
	"go.mau.fi/util/jsontime"
	"google.golang.org/protobuf/proto"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"go.mau.fi/mautrix-gmessages/pkg/connector/gmdb"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

const (
	reconnectSyncCount = 25
	chatListPageSize   = 25
	// chatListSyncPageDelay spaces out the chats synced once per login, so room creation and
	// backfill requests for large inboxes don't all hit the phone at once.
	chatListSyncPageDelay = 30 * time.Second
)

type listConversationsFunc func(context.Context, *gmproto.ListConversationsRequest) (*gmproto.ListConversationsResponse, error)

type folderSyncLimit struct {
	Folder gmproto.ListConversationsRequest_Folder
	Limit  int
}

func (c *Config) syncFolderLimits() []folderSyncLimit {
	return []folderSyncLimit{
		{Folder: gmproto.ListConversationsRequest_INBOX, Limit: c.InitialChatSyncCount},
		{Folder: gmproto.ListConversationsRequest_ARCHIVE, Limit: c.InitialArchiveSyncCount},
	}
}

func recentSyncLimit(limit int) int {
	if limit < 0 || limit > reconnectSyncCount {
		return reconnectSyncCount
	}
	return limit
}

func (c *Config) recentSyncFolders() []folderSyncLimit {
	var folders []folderSyncLimit
	for _, folder := range c.syncFolderLimits() {
		if limit := recentSyncLimit(folder.Limit); limit > 0 {
			folders = append(folders, folderSyncLimit{Folder: folder.Folder, Limit: limit})
		}
	}
	return folders
}

// initialSyncFolders returns the folders to page through once per login. Folders that are
// disabled or already fully covered by the per-connection sync are skipped.
func (c *Config) initialSyncFolders() []folderSyncLimit {
	var folders []folderSyncLimit
	for _, folder := range c.syncFolderLimits() {
		if folder.Limit < 0 || folder.Limit > reconnectSyncCount {
			folders = append(folders, folder)
		}
	}
	return folders
}

func listRecentConversations(ctx context.Context, list listConversationsFunc, folders []folderSyncLimit) ([]*gmproto.Conversation, error) {
	var convs []*gmproto.Conversation
	for _, folder := range folders {
		resp, err := list(ctx, &gmproto.ListConversationsRequest{
			Count:  int64(folder.Limit),
			Folder: folder.Folder,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to list %s conversations: %w", folder.Folder, err)
		}
		convs = append(convs, resp.GetConversations()...)
	}
	return convs, nil
}

// listConversationPages lists up to limit conversations in the folder by following the
// response cursor, waiting pageDelay before fetching each page after the first. A negative
// limit lists the whole folder.
func listConversationPages(ctx context.Context, list listConversationsFunc, folder gmproto.ListConversationsRequest_Folder, limit int, pageDelay time.Duration) iter.Seq2[[]*gmproto.Conversation, error] {
	return func(yield func([]*gmproto.Conversation, error) bool) {
		var cursor *gmproto.Cursor
		var listed int
		for limit < 0 || listed < limit {
			if listed > 0 && pageDelay > 0 {
				select {
				case <-time.After(pageDelay):
				case <-ctx.Done():
					yield(nil, ctx.Err())
					return
				}
			}
			count := chatListPageSize
			if limit >= 0 {
				count = min(count, limit-listed)
			}
			resp, err := list(ctx, &gmproto.ListConversationsRequest{
				Count:  int64(count),
				Folder: folder,
				Cursor: cursor,
			})
			if err != nil {
				yield(nil, fmt.Errorf("failed to list %s conversations: %w", folder, err))
				return
			}
			page := resp.GetConversations()
			if limit >= 0 && listed+len(page) > limit {
				page = page[:limit-listed]
			}
			listed += len(page)
			next := resp.GetCursor()
			zerolog.Ctx(ctx).Debug().
				Stringer("folder", folder).
				Int("page_count", len(page)).
				Bool("has_next_page", next != nil).
				Msg("Listed chat list page")
			if !yield(page, nil) || len(page) == 0 || next == nil || proto.Equal(next, cursor) {
				return
			}
			cursor = next
		}
	}
}

func (gc *GMClient) SyncConversations(ctx context.Context, lastDataReceived time.Time, minimalSync bool) (foundGap bool, err error) {
	gc.missedEvents.lock.Lock()
	startResetGen := gc.missedEvents.resetGen
	startPendingGen := gc.missedEvents.pendingGen
	gc.missedEvents.lock.Unlock()
	return gc.executeSerializedSync(ctx, lastDataReceived, minimalSync, startResetGen, 0, startPendingGen, false)
}

func (gc *GMClient) syncConversations(ctx context.Context, lastDataReceived time.Time, minimalSync bool, startResetGen, startPendingGen uint64) (foundGap bool, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = exerrors.RecoverToError(v)
			zerolog.Ctx(ctx).
				Err(err).
				Bytes(zerolog.ErrorStackFieldName, debug.Stack()).
				Msg("Conversation sync panicked")
		}
	}()
	gc.missedEvents.lock.Lock()
	switched := gc.SwitchedToGoogleLogin
	disconnected := gc.missedEvents.disconnected
	stale := gc.missedEvents.resetGen != startResetGen
	gc.missedEvents.lock.Unlock()
	if switched {
		return false, libgm.ErrResponseWasAccountChange
	}
	if disconnected {
		return false, libgm.ErrConnectionClosed
	}
	if stale {
		return false, nil
	}
	gc.syncingConversations.Store(true)
	defer gc.syncingConversations.Store(false)
	log := zerolog.Ctx(ctx)
	log.Info().Msg("Fetching conversation list")
	convs, err := listRecentConversations(ctx, gc.Client.ListConversations, gc.Main.Config.recentSyncFolders())
	if err != nil {
		log.Err(err).Msg("Failed to get conversation list")
		return false, err
	}
	gc.lastConversationList.Store(time.Now().UnixMilli())
	log.Info().Int("count", len(convs)).Msg("Syncing conversations")
	var newestMessageTS time.Time
	for _, conv := range convs {
		lastMessageTS := time.UnixMicro(conv.GetLastMessageTimestamp())
		if lastMessageTS.After(newestMessageTS) {
			newestMessageTS = lastMessageTS
		}
		if !lastDataReceived.IsZero() && lastMessageTS.After(lastDataReceived) {
			log.Warn().
				Time("last_message_ts", lastMessageTS).
				Time("last_data_received", lastDataReceived).
				Msg("Conversation's last message is newer than last data received time")
			minimalSync = false
			foundGap = true
		}
	}
	if lastDataReceived.IsZero() && minimalSync {
		log.Warn().Msg("Minimal sync called without last data received time")
	}
	gc.missedEvents.lock.Lock()
	if gc.missedEvents.disconnected {
		gc.missedEvents.lock.Unlock()
		return false, libgm.ErrConnectionClosed
	}
	if gc.missedEvents.resetGen != startResetGen {
		gc.missedEvents.lock.Unlock()
		return false, nil
	}
	if gc.SwitchedToGoogleLogin {
		gc.missedEvents.lock.Unlock()
		return false, libgm.ErrResponseWasAccountChange
	}
	gc.clearMissedEventsBackoffLocked()
	if (!minimalSync || foundGap) && newestMessageTS.After(gc.missedEvents.lastDataReceived) {
		// The sync below covers everything up to newestMessageTS, so advance the marker
		// to avoid re-detecting the same gap on the next stall check.
		gc.missedEvents.lastDataReceived = newestMessageTS
	}
	if gc.missedEvents.pendingGen == startPendingGen && gc.missedEvents.hasPendingLocked() {
		if !minimalSync || (!gc.missedEvents.pendingFull && !lastDataReceived.IsZero() && !gc.missedEvents.pendingAnchor.IsZero() && !lastDataReceived.After(gc.missedEvents.pendingAnchor)) {
			gc.missedEvents.pendingAnchor = time.Time{}
			gc.missedEvents.pendingFull = false
		}
	}
	gc.missedEvents.lock.Unlock()
	if minimalSync {
		gc.syncReadState(ctx, convs)
		log.Debug().Msg("Minimal sync with no recent messages, not syncing conversations")
		return
	}
	for _, conv := range convs {
		gc.chatInfoCache.GetOrSet(conv.ConversationID, conv)
		gc.syncConversation(ctx, conv, "sync")
	}
	if !gc.Meta.IsChatListSynced() {
		go gc.syncChatList(ctx)
	}
	return
}

func (gc *GMClient) syncChatList(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if !gc.stopChatListSync.CompareAndSwap(nil, &cancel) {
		return
	}
	defer gc.stopChatListSync.CompareAndSwap(&cancel, nil)
	if !gc.ready {
		return
	}
	log := gc.UserLogin.Log.With().Str("action", "sync chat list").Logger()
	ctx = log.WithContext(ctx)
	defer func() {
		if v := recover(); v != nil {
			log.Err(exerrors.RecoverToError(v)).
				Bytes(zerolog.ErrorStackFieldName, debug.Stack()).
				Msg("Chat list sync panicked")
		}
	}()
	var chatCount int
	for _, folder := range gc.Main.Config.initialSyncFolders() {
		if chatCount > 0 {
			select {
			case <-time.After(chatListSyncPageDelay):
			case <-ctx.Done():
				return
			}
		}
		log.Info().Stringer("folder", folder.Folder).Int("limit", folder.Limit).Msg("Syncing chat list folder")
		for page, err := range listConversationPages(ctx, gc.Client.ListConversations, folder.Folder, folder.Limit, chatListSyncPageDelay) {
			if err != nil {
				if ctx.Err() == nil {
					log.Err(err).Stringer("folder", folder.Folder).Int("chat_count", chatCount).Msg("Failed to sync chat list")
				}
				return
			}
			for _, conv := range page {
				gc.chatInfoCache.GetOrSet(conv.ConversationID, conv)
				gc.syncConversation(ctx, conv, "sync")
			}
			chatCount += len(page)
		}
	}
	if !gc.Meta.MarkChatListSynced(ctx) {
		return
	}
	if err := gc.UserLogin.Save(ctx); err != nil {
		log.Err(err).Msg("Failed to save user login after initial chat list sync")
	}
	log.Info().Int("chat_count", chatCount).Msg("Initial chat list sync complete")
}

const (
	missedEventsRetryInitialBackoff = 2 * time.Minute
	missedEventsRetryMaxBackoff     = 30 * time.Minute
)

type missedEventsState struct {
	syncLock sync.Mutex
	lock     sync.Mutex

	disconnected           bool
	noDataReceivedRecently bool
	lastDataReceived       time.Time

	pendingAnchor time.Time
	pendingFull   bool
	pendingGen    uint64

	failStreak int
	retryAfter time.Time
	retryTimer *time.Timer
	timerGen   uint64

	syncRunning        bool
	inFlightPendingGen uint64
	syncQueued         bool
	bypassBackoff      bool
	backoffGen         uint64
	resetGen           uint64
	successGen         uint64
	failGen            uint64
	wakeCh             chan struct{}
}

func (m *missedEventsState) inBackoffLocked(now time.Time) bool {
	return !m.retryAfter.IsZero() && now.Before(m.retryAfter)
}

func (m *missedEventsState) hasPendingLocked() bool {
	return !m.pendingAnchor.IsZero() || m.pendingFull
}

func (m *missedEventsState) recordPendingLocked(anchor time.Time, full bool) {
	if anchor.IsZero() && !full {
		return
	}
	if !anchor.IsZero() && (m.pendingAnchor.IsZero() || anchor.Before(m.pendingAnchor)) {
		m.pendingAnchor = anchor
	}
	if full {
		m.pendingFull = true
	}
	m.pendingGen++
}

func (m *missedEventsState) ensureWakeChLocked() chan struct{} {
	if m.wakeCh == nil {
		m.wakeCh = make(chan struct{})
	}
	return m.wakeCh
}

func (m *missedEventsState) wakeLocked() {
	if m.wakeCh != nil {
		close(m.wakeCh)
		m.wakeCh = nil
	}
}

func (m *missedEventsState) stopRetryTimerLocked() {
	m.timerGen++
	if m.retryTimer != nil {
		m.retryTimer.Stop()
		m.retryTimer = nil
	}
}

func (m *missedEventsState) finishQueuedLocked(resetGen uint64) {
	if m.resetGen == resetGen && m.syncQueued {
		m.syncQueued = false
		m.bypassBackoff = false
		if !m.syncRunning {
			m.wakeLocked()
		}
	}
}

func (gc *GMClient) requestPendingSyncLocked(now time.Time, bypassBackoff, forceWhileInFlight bool) (uint64, bool) {
	if gc.missedEvents.disconnected || gc.SwitchedToGoogleLogin || !gc.missedEvents.hasPendingLocked() {
		return 0, false
	}
	if bypassBackoff {
		gc.missedEvents.bypassBackoff = true
	}
	if !gc.missedEvents.bypassBackoff && gc.missedEvents.inBackoffLocked(now) {
		gc.scheduleMissedEventsRetryLocked(now)
		return 0, false
	}
	gc.missedEvents.stopRetryTimerLocked()
	if gc.missedEvents.syncQueued {
		return 0, false
	}
	if !forceWhileInFlight && gc.missedEvents.syncRunning && gc.missedEvents.inFlightPendingGen == gc.missedEvents.pendingGen {
		return 0, false
	}
	gc.missedEvents.syncQueued = true
	return gc.missedEvents.resetGen, true
}

func (gc *GMClient) requestAdHocSyncLocked(now time.Time) (uint64, bool) {
	if gc.missedEvents.disconnected || gc.SwitchedToGoogleLogin || gc.missedEvents.inBackoffLocked(now) || gc.missedEvents.syncQueued || gc.missedEvents.syncRunning {
		return 0, false
	}
	gc.missedEvents.syncQueued = true
	return gc.missedEvents.resetGen, true
}

func (gc *GMClient) isSwitchedToGoogleLogin() bool {
	gc.missedEvents.lock.Lock()
	switched := gc.SwitchedToGoogleLogin
	gc.missedEvents.lock.Unlock()
	return switched
}

func (gc *GMClient) clearMissedEventsBackoffLocked() {
	gc.missedEvents.backoffGen++
	gc.missedEvents.retryAfter = time.Time{}
	gc.missedEvents.failStreak = 0
	gc.missedEvents.wakeLocked()
	gc.missedEvents.stopRetryTimerLocked()
}

func (gc *GMClient) scheduleMissedEventsRetryLocked(now time.Time) {
	if gc.missedEvents.disconnected || gc.SwitchedToGoogleLogin || gc.missedEvents.retryTimer != nil || !gc.missedEvents.hasPendingLocked() {
		return
	}
	delay := gc.missedEvents.retryAfter.Sub(now)
	if delay <= 0 {
		return
	}
	gc.missedEvents.timerGen++
	timerGen := gc.missedEvents.timerGen
	gc.missedEvents.retryTimer = time.AfterFunc(delay, func() {
		gc.runDeferredMissedEventsRetry(timerGen)
	})
}

func (gc *GMClient) missedEventsRetryCtx() context.Context {
	log := gc.UserLogin.Log.With().Str("action", "retry missed events sync").Logger()
	return log.WithContext(gc.Main.br.BackgroundCtx)
}

func (gc *GMClient) runDeferredMissedEventsRetry(timerGen uint64) {
	now := time.Now()
	gc.missedEvents.lock.Lock()
	if gc.missedEvents.timerGen != timerGen {
		gc.missedEvents.lock.Unlock()
		return
	}
	gc.missedEvents.retryTimer = nil
	if gc.Client == nil {
		gc.missedEvents.lock.Unlock()
		return
	}
	resetGen, ok := gc.requestPendingSyncLocked(now, false, false)
	gc.missedEvents.lock.Unlock()
	if ok {
		gc.queuePendingSync(gc.missedEventsRetryCtx(), resetGen, "Retrying missed-event sync after backoff")
	}
}

func (gc *GMClient) clearMissedEventsBackoffAndQueuePending(ctx context.Context) {
	gc.missedEvents.lock.Lock()
	gc.clearMissedEventsBackoffLocked()
	resetGen, shouldRetry := gc.requestPendingSyncLocked(time.Now(), false, true)
	gc.missedEvents.lock.Unlock()
	if shouldRetry {
		gc.queuePendingSync(ctx, resetGen, "Phone responding again, checking for missed events")
	}
}

func (gc *GMClient) recordLastDataReceived(update bool) time.Time {
	gc.missedEvents.lock.Lock()
	prev := gc.missedEvents.lastDataReceived
	if update && !gc.SwitchedToGoogleLogin && !gc.missedEvents.noDataReceivedRecently {
		gc.missedEvents.lastDataReceived = time.Now()
	}
	gc.missedEvents.lock.Unlock()
	return prev
}

func (gc *GMClient) markNoDataReceived() bool {
	gc.missedEvents.lock.Lock()
	gc.missedEvents.noDataReceivedRecently = true
	shouldRecover := !gc.SwitchedToGoogleLogin && !gc.missedEvents.disconnected
	gc.missedEvents.lock.Unlock()
	return shouldRecover
}

func (gc *GMClient) clearReceiveStallAnchor() {
	gc.missedEvents.lock.Lock()
	if !gc.missedEvents.disconnected {
		gc.missedEvents.noDataReceivedRecently = false
		gc.missedEvents.lastDataReceived = time.Time{}
		gc.missedEvents.wakeLocked()
	}
	gc.missedEvents.lock.Unlock()
}

func (gc *GMClient) setSwitchedToGoogleLogin(ctx context.Context, switched bool) {
	var shouldResync bool
	var resetGen uint64
	gc.missedEvents.lock.Lock()
	wasSwitched := gc.SwitchedToGoogleLogin
	gc.SwitchedToGoogleLogin = switched
	if switched {
		gc.missedEvents.bypassBackoff = false
		gc.missedEvents.wakeLocked()
		gc.missedEvents.stopRetryTimerLocked()
	} else {
		gc.clearMissedEventsBackoffLocked()
		if wasSwitched {
			gc.missedEvents.noDataReceivedRecently = false
			gc.missedEvents.recordPendingLocked(gc.missedEvents.lastDataReceived, true)
			if now := time.Now(); now.After(gc.missedEvents.lastDataReceived) {
				gc.missedEvents.lastDataReceived = now
			}
		}
		resetGen, shouldResync = gc.requestPendingSyncLocked(time.Now(), true, true)
	}
	gc.missedEvents.lock.Unlock()
	if switched != wasSwitched {
		gc.resetPushStream()
	}
	if shouldResync {
		gc.queuePendingSync(ctx, resetGen, "")
	}
}

func (gc *GMClient) handleBrowserActiveSync(ctx context.Context, log *zerolog.Logger, prevLastDataReceived time.Time, newSessionID string, wasInactive bool) {
	sessionIDChanged := gc.sessionID != newSessionID
	now := time.Now()
	gc.missedEvents.lock.Lock()
	hadNoDataReceived := gc.missedEvents.noDataReceivedRecently
	if hadNoDataReceived {
		gc.missedEvents.recordPendingLocked(gc.missedEvents.lastDataReceived, false)
		gc.missedEvents.noDataReceivedRecently = false
		gc.missedEvents.wakeLocked()
	}
	if gc.missedEvents.disconnected || gc.SwitchedToGoogleLogin {
		gc.missedEvents.lock.Unlock()
		return
	}
	freshSync := sessionIDChanged || wasInactive
	if freshSync {
		gc.missedEvents.recordPendingLocked(prevLastDataReceived, true)
	}
	lastDataReceived := gc.missedEvents.pendingAnchor
	if lastDataReceived.IsZero() {
		lastDataReceived = now
	}
	gc.missedEvents.lastDataReceived = now
	inBackoff := gc.missedEvents.inBackoffLocked(now)
	hasPending := gc.missedEvents.hasPendingLocked()
	shouldResync := freshSync || (hasPending && !inBackoff)
	suppressedByBackoff := hasPending && !shouldResync
	var resetGen uint64
	var shouldQueuePending bool
	var shouldReadSync bool
	if shouldResync {
		resetGen, shouldQueuePending = gc.requestPendingSyncLocked(now, freshSync, freshSync)
	} else if suppressedByBackoff {
		gc.scheduleMissedEventsRetryLocked(now)
	} else if time.Since(time.UnixMilli(gc.lastConversationList.Load())) > browserActiveReadSyncInterval {
		resetGen, shouldReadSync = gc.requestAdHocSyncLocked(now)
	}
	gc.missedEvents.lock.Unlock()
	if shouldResync {
		log.Debug().
			Str("old_session_id", gc.sessionID).
			Str("new_session_id", newSessionID).
			Bool("was_inactive", wasInactive).
			Bool("had_no_data_received", hadNoDataReceived).
			Time("last_data_received", lastDataReceived).
			Msg("Session ID changed for browser active event, resyncing")
		gc.sessionID = newSessionID
		if shouldQueuePending {
			gc.queuePendingSync(ctx, resetGen, "")
		}
	} else if suppressedByBackoff {
		log.Debug().
			Str("session_id", gc.sessionID).
			Time("last_data_received", lastDataReceived).
			Msg("Skipping missed-event resync on browser active event during backoff")
	} else {
		log.Debug().
			Str("session_id", gc.sessionID).
			Bool("was_inactive", wasInactive).
			Bool("had_no_data_received", hadNoDataReceived).
			Time("last_data_received", lastDataReceived).
			Msg("Session ID didn't change for browser active event, not resyncing")
		if shouldReadSync {
			log.Debug().Msg("Syncing read state from conversation list")
			gc.queueAdHocSync(ctx, resetGen, now)
		}
	}
}

func (gc *GMClient) handleMobileDatabaseSyncComplete(ctx context.Context, log *zerolog.Logger) {
	gc.missedEvents.lock.Lock()
	lastDataReceived := gc.missedEvents.lastDataReceived
	resetGen, shouldSync := gc.requestAdHocSyncLocked(time.Now())
	gc.missedEvents.lock.Unlock()
	if shouldSync {
		log.Debug().Msg("Making minimal sync due to mobile database sync complete event")
		gc.queueAdHocSync(ctx, resetGen, lastDataReceived)
	}
}

func (gc *GMClient) resetMissedEventsState(disconnected bool) {
	gc.missedEvents.lock.Lock()
	gc.missedEvents.disconnected = disconnected
	gc.missedEvents.resetGen++
	gc.missedEvents.syncQueued = false
	gc.missedEvents.syncRunning = false
	gc.missedEvents.inFlightPendingGen = 0
	gc.missedEvents.bypassBackoff = false
	gc.clearMissedEventsBackoffLocked()
	gc.missedEvents.noDataReceivedRecently = false
	gc.missedEvents.lastDataReceived = time.Time{}
	gc.missedEvents.pendingAnchor = time.Time{}
	gc.missedEvents.pendingFull = false
	gc.missedEvents.pendingGen++
	gc.SwitchedToGoogleLogin = false
	gc.missedEvents.lock.Unlock()
}

func (gc *GMClient) handleDataResume(ctx context.Context, dataTS time.Time) {
	now := time.Now()
	gc.missedEvents.lock.Lock()
	hadNoData := false
	if gc.missedEvents.noDataReceivedRecently {
		hadNoData = true
		gc.missedEvents.recordPendingLocked(gc.missedEvents.lastDataReceived, false)
		gc.missedEvents.noDataReceivedRecently = false
		gc.missedEvents.wakeLocked()
	}
	if dataTS.After(gc.missedEvents.lastDataReceived) {
		gc.missedEvents.lastDataReceived = dataTS
	}
	resetGen, shouldResync := gc.requestPendingSyncLocked(now, false, false)
	gc.missedEvents.lock.Unlock()
	if hadNoData || shouldResync {
		gc.resetPushStream()
		if shouldResync {
			gc.queuePendingSync(ctx, resetGen, "Data resumed after quiet period, checking for missed events")
		}
	}
}

func (gc *GMClient) endPushThrottle(ctx context.Context, dataTS time.Time) {
	gc.resetPushStream()
	gc.pushThrottled.Store(false)
	gc.lastPushThrottleEnd = time.Now()
	now := time.Now()
	gc.missedEvents.lock.Lock()
	anchor := gc.pushThrottleAnchor
	if anchor.IsZero() || (!gc.missedEvents.lastDataReceived.IsZero() && gc.missedEvents.lastDataReceived.Before(anchor)) {
		anchor = gc.missedEvents.lastDataReceived
	}
	if gc.missedEvents.noDataReceivedRecently {
		gc.missedEvents.recordPendingLocked(gc.missedEvents.lastDataReceived, false)
		gc.missedEvents.noDataReceivedRecently = false
		gc.missedEvents.wakeLocked()
	}
	if dataTS.After(gc.missedEvents.lastDataReceived) {
		gc.missedEvents.lastDataReceived = dataTS
	}
	gc.missedEvents.recordPendingLocked(anchor, false)
	switched := gc.SwitchedToGoogleLogin
	disconnected := gc.missedEvents.disconnected
	resetGen, shouldRun := gc.requestPendingSyncLocked(now, false, false)
	gc.missedEvents.lock.Unlock()
	gc.pushThrottleStarted = time.Time{}
	gc.pushThrottleAnchor = time.Time{}
	if shouldRun {
		gc.queuePendingSync(ctx, resetGen, "Push throttling ended, checking for missed events")
	}
	if !disconnected && !switched {
		go gc.resyncChatsWithPendingSends(context.WithoutCancel(ctx))
	}
}

func (gc *GMClient) queuePendingSync(ctx context.Context, resetGen uint64, logMsg string) {
	gc.runInMessageOrder(func() {
		if logMsg != "" {
			zerolog.Ctx(ctx).Debug().Msg(logMsg)
		}
		gc.runQueuedSync(ctx, resetGen, time.Time{}, true)
	})
}

func (gc *GMClient) queueAdHocSync(ctx context.Context, resetGen uint64, anchor time.Time) {
	gc.runInMessageOrder(func() {
		gc.runQueuedSync(ctx, resetGen, anchor, false)
	})
}

func (gc *GMClient) runQueuedSync(ctx context.Context, resetGen uint64, adHocAnchor time.Time, pendingOnly bool) {
	now := time.Now()
	gc.missedEvents.lock.Lock()
	if gc.missedEvents.resetGen != resetGen || gc.missedEvents.disconnected || gc.SwitchedToGoogleLogin {
		gc.missedEvents.finishQueuedLocked(resetGen)
		gc.missedEvents.lock.Unlock()
		return
	}
	bypassBackoff := gc.missedEvents.bypassBackoff
	gc.missedEvents.bypassBackoff = false
	hasPending := gc.missedEvents.hasPendingLocked()
	if pendingOnly && !hasPending {
		gc.missedEvents.finishQueuedLocked(resetGen)
		gc.missedEvents.lock.Unlock()
		return
	}
	if !bypassBackoff && gc.missedEvents.inBackoffLocked(now) {
		if hasPending {
			gc.scheduleMissedEventsRetryLocked(now)
		}
		gc.missedEvents.finishQueuedLocked(resetGen)
		gc.missedEvents.lock.Unlock()
		return
	}
	anchor := adHocAnchor
	minimalSync := true
	if !gc.missedEvents.pendingAnchor.IsZero() && (anchor.IsZero() || gc.missedEvents.pendingAnchor.Before(anchor)) {
		anchor = gc.missedEvents.pendingAnchor
	}
	if gc.missedEvents.pendingFull {
		minimalSync = false
	}
	startBackoffGen := gc.missedEvents.backoffGen
	startPendingGen := gc.missedEvents.pendingGen
	gc.missedEvents.syncQueued = false
	gc.missedEvents.syncRunning = true
	gc.missedEvents.inFlightPendingGen = startPendingGen
	gc.missedEvents.lock.Unlock()

	_, _ = gc.executeSerializedSync(ctx, anchor, minimalSync, resetGen, startBackoffGen, startPendingGen, true)
}

func (gc *GMClient) executeSerializedSync(ctx context.Context, anchor time.Time, minimalSync bool, startResetGen, startBackoffGen, startPendingGen uint64, managed bool) (foundGap bool, err error) {
	var followUpResetGen uint64
	var shouldQueueFollowUp bool
	defer func() {
		if shouldQueueFollowUp {
			gc.queuePendingSync(gc.missedEventsRetryCtx(), followUpResetGen, "Catching up pending missed events")
		}
	}()

	gc.missedEvents.syncLock.Lock()
	defer gc.missedEvents.syncLock.Unlock()
	defer func() {
		gc.missedEvents.lock.Lock()
		if gc.missedEvents.resetGen == startResetGen {
			if err == nil {
				gc.missedEvents.successGen++
			} else {
				gc.missedEvents.failGen++
			}
			if managed {
				gc.missedEvents.syncRunning = false
				gc.missedEvents.inFlightPendingGen = 0
			}
			if err == nil {
				followUpResetGen, shouldQueueFollowUp = gc.requestPendingSyncLocked(time.Now(), false, false)
			}
			gc.missedEvents.wakeLocked()
		}
		gc.missedEvents.lock.Unlock()
	}()

	foundGap, err = gc.syncConversations(ctx, anchor, minimalSync, startResetGen, startPendingGen)
	if err != nil && managed {
		gc.recordSyncFailure(startResetGen, startBackoffGen, err)
	}
	return foundGap, err
}

func (gc *GMClient) recordSyncFailure(startResetGen, startBackoffGen uint64, err error) {
	now := time.Now()
	gc.missedEvents.lock.Lock()
	if gc.missedEvents.resetGen != startResetGen || gc.missedEvents.disconnected || gc.SwitchedToGoogleLogin || errors.Is(err, libgm.ErrClientIsNil) {
		gc.missedEvents.lock.Unlock()
		return
	}
	backoffClearedMidFlight := gc.missedEvents.backoffGen != startBackoffGen
	if !backoffClearedMidFlight {
		gc.missedEvents.failStreak++
		backoff := min(missedEventsRetryInitialBackoff<<min(gc.missedEvents.failStreak-1, 4), missedEventsRetryMaxBackoff)
		gc.missedEvents.retryAfter = now.Add(backoff)
		gc.missedEvents.stopRetryTimerLocked()
		gc.UserLogin.Log.Debug().
			Err(err).
			Int("fail_streak", gc.missedEvents.failStreak).
			Dur("backoff", backoff).
			Msg("Backing off conversation list sync after failure")
	}
	followUpResetGen, shouldRetryNow := gc.requestPendingSyncLocked(now, false, backoffClearedMidFlight)
	gc.missedEvents.lock.Unlock()
	if shouldRetryNow {
		gc.queuePendingSync(gc.missedEventsRetryCtx(), followUpResetGen, "Retrying missed-event sync after backoff cleared")
	}
}

// pendingSend records where a message that hasn't been echoed back yet was sent, so the chat
// can be resynced if the phone never sends the remote echo.
type pendingSend struct {
	convID string
	sentAt time.Time
}

const browserActiveReadSyncInterval = 1 * time.Hour

const (
	pendingSendTrackMaxAge = 1 * time.Hour
	pendingSendResyncDelay = 15 * time.Second
	pushThrottleDrainGrace = 2 * time.Second
)

func (gc *GMClient) trackPendingSend(txnID networkid.TransactionID, convID string) {
	if txnID == "" || convID == "" {
		return
	}
	gc.pendingSendsLock.Lock()
	defer gc.pendingSendsLock.Unlock()
	gc.pendingSends[txnID] = pendingSend{convID: convID, sentAt: time.Now()}
}

func (gc *GMClient) untrackPendingSend(txnID networkid.TransactionID) {
	if txnID == "" {
		return
	}
	gc.pendingSendsLock.Lock()
	defer gc.pendingSendsLock.Unlock()
	delete(gc.pendingSends, txnID)
}

func (gc *GMClient) pendingSendChats() map[string]struct{} {
	gc.pendingSendsLock.Lock()
	defer gc.pendingSendsLock.Unlock()
	convIDs := make(map[string]struct{})
	for txnID, send := range gc.pendingSends {
		if time.Since(send.sentAt) > pendingSendTrackMaxAge {
			delete(gc.pendingSends, txnID)
			continue
		}
		convIDs[send.convID] = struct{}{}
	}
	return convIDs
}

// resyncChatsWithPendingSends is triggered when the phone reports that it has stopped
// throttling pushes. Grab any pending sends without echos and sync those conversations.
func (gc *GMClient) resyncChatsWithPendingSends(ctx context.Context) {
	if !gc.pendingSendResyncPending.CompareAndSwap(false, true) {
		return
	}
	select {
	case <-time.After(pendingSendResyncDelay):
	case <-ctx.Done():
		gc.pendingSendResyncPending.Store(false)
		return
	}
	gc.pendingSendResyncPending.Store(false)
	convIDs := gc.pendingSendChats()
	if len(convIDs) == 0 {
		return
	}
	cli := gc.Client
	if cli == nil || gc.isSwitchedToGoogleLogin() {
		return
	}
	log := gc.UserLogin.Log.With().Str("action", "resync chats with pending sends").Logger()
	ctx = log.WithContext(ctx)
	log.Debug().
		Int("pending_chat_count", len(convIDs)).
		Msg("Push throttling ended with sends still waiting for an echo, resyncing affected chats")
	var resynced int
	for convID := range convIDs {
		conv, err := cli.GetConversation(ctx, convID)
		if err != nil {
			log.Err(err).Str("conversation_id", convID).Msg("Failed to get conversation to resync pending sends")
			continue
		} else if conv == nil {
			continue
		}
		switch conv.GetStatus() {
		case gmproto.ConversationStatus_ACTIVE, gmproto.ConversationStatus_ARCHIVED, gmproto.ConversationStatus_KEEP_ARCHIVED:
		default:
			continue
		}
		gc.chatInfoCache.Set(convID, conv)
		gc.Main.br.QueueRemoteEvent(gc.UserLogin, &GMChatResync{
			g:             gc,
			Conv:          conv,
			AllowBackfill: true,
			OnlyBackfill:  true,
		})
		resynced++
	}
	log.Debug().
		Int("resynced", resynced).
		Int("failed", len(convIDs)-resynced).
		Msg("Queued backfills for chats with pending sends")
}

const (
	stallRecoveryInitialDelay = 2 * time.Minute
	stallRecoveryRecheckDelay = 5 * time.Minute
)

// recoverReceiveStall is triggered when libgm reports that no data has been received
// recently. The ditto pinger has just sent a GET_UPDATES poke, so give it a moment to
// deliver any queued events, then compare the phone's actual conversation state with the
// events we've received. If the phone has newer data than the event stream delivered,
// the push subscription has gone stale even though the connection looks healthy: sync
// the gap and re-arm the subscription, escalating to a full reconnect (which gets a new
// listener session) if that isn't enough.
func (gc *GMClient) waitForStallDelay(ctx context.Context, delay time.Duration, stallResetGen uint64) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		gc.missedEvents.lock.Lock()
		if gc.missedEvents.resetGen != stallResetGen || gc.missedEvents.disconnected || gc.SwitchedToGoogleLogin || !gc.missedEvents.noDataReceivedRecently {
			gc.missedEvents.lock.Unlock()
			return false
		}
		wakeCh := gc.missedEvents.ensureWakeChLocked()
		gc.missedEvents.lock.Unlock()
		select {
		case <-timer.C:
			return true
		case <-wakeCh:
		case <-ctx.Done():
			return false
		}
	}
}

func (gc *GMClient) recoverReceiveStall(ctx context.Context) {
	if !gc.Main.Config.HackyStallDetect || !gc.stallRecoveryRunning.CompareAndSwap(false, true) {
		return
	}
	defer gc.stallRecoveryRunning.Store(false)
	log := gc.UserLogin.Log.With().Str("action", "receive stall recovery").Logger()
	ctx = log.WithContext(ctx)
	gc.missedEvents.lock.Lock()
	if gc.missedEvents.disconnected || gc.SwitchedToGoogleLogin || !gc.missedEvents.noDataReceivedRecently {
		gc.missedEvents.lock.Unlock()
		return
	}
	stallResetGen := gc.missedEvents.resetGen
	gc.missedEvents.lock.Unlock()
	delay := stallRecoveryInitialDelay
	for attempt := range 3 {
		if !gc.waitForStallDelay(ctx, delay, stallResetGen) {
			return
		}
		delay = stallRecoveryRecheckDelay
		gc.missedEvents.lock.Lock()
		if gc.missedEvents.resetGen != stallResetGen || gc.missedEvents.disconnected || gc.SwitchedToGoogleLogin {
			gc.missedEvents.lock.Unlock()
			return
		}
		if !gc.missedEvents.noDataReceivedRecently {
			gc.missedEvents.lock.Unlock()
			log.Debug().Msg("Data started flowing again, no stall recovery needed")
			return
		}
		anchor := gc.missedEvents.lastDataReceived
		if anchor.IsZero() {
			gc.missedEvents.lock.Unlock()
			return
		}
		startSuccessGen := gc.missedEvents.successGen
		startFailGen := gc.missedEvents.failGen
		gc.missedEvents.lock.Unlock()
		for {
			now := time.Now()
			gc.missedEvents.lock.Lock()
			if gc.missedEvents.resetGen != stallResetGen || gc.missedEvents.disconnected || gc.SwitchedToGoogleLogin {
				gc.missedEvents.lock.Unlock()
				return
			}
			if !gc.missedEvents.noDataReceivedRecently {
				gc.missedEvents.lock.Unlock()
				log.Debug().Msg("Data started flowing again, no stall recovery needed")
				return
			}
			if gc.missedEvents.failGen != startFailGen {
				gc.missedEvents.lock.Unlock()
				return
			}
			if gc.missedEvents.successGen != startSuccessGen {
				foundGap := gc.missedEvents.lastDataReceived.After(anchor)
				gc.missedEvents.lock.Unlock()
				if !foundGap {
					log.Debug().Int("attempt", attempt).Msg("No receive stall detected")
					return
				}
				break
			}
			wait := gc.missedEvents.retryAfter.Sub(now)
			busy := gc.missedEvents.syncRunning || gc.missedEvents.syncQueued
			if wait > 0 || busy {
				wakeCh := gc.missedEvents.ensureWakeChLocked()
				gc.missedEvents.lock.Unlock()
				if wait > 0 && !busy {
					timer := time.NewTimer(wait)
					select {
					case <-timer.C:
					case <-wakeCh:
						timer.Stop()
					case <-ctx.Done():
						timer.Stop()
						return
					}
				} else {
					select {
					case <-wakeCh:
					case <-ctx.Done():
						return
					}
				}
				continue
			}
			gc.missedEvents.lock.Unlock()
			cli := gc.Client
			if cli == nil || !gc.ready || !gc.PhoneResponding || gc.browserInactiveType != "" {
				return
			}
			gc.missedEvents.lock.Lock()
			if gc.missedEvents.resetGen != stallResetGen || gc.missedEvents.disconnected || gc.SwitchedToGoogleLogin || !gc.missedEvents.noDataReceivedRecently {
				gc.missedEvents.lock.Unlock()
				return
			}
			if gc.missedEvents.failGen != startFailGen || gc.missedEvents.successGen != startSuccessGen ||
				gc.missedEvents.inBackoffLocked(time.Now()) || gc.missedEvents.syncRunning || gc.missedEvents.syncQueued {
				gc.missedEvents.lock.Unlock()
				continue
			}
			gc.missedEvents.stopRetryTimerLocked()
			gc.missedEvents.syncQueued = true
			wakeCh := gc.missedEvents.ensureWakeChLocked()
			gc.missedEvents.lock.Unlock()
			gc.queueAdHocSync(ctx, stallResetGen, anchor)
			select {
			case <-wakeCh:
			case <-ctx.Done():
				return
			}
		}
		gc.missedEvents.lock.Lock()
		abort := gc.missedEvents.resetGen != stallResetGen || gc.missedEvents.disconnected || gc.SwitchedToGoogleLogin || !gc.missedEvents.noDataReceivedRecently
		gc.missedEvents.lock.Unlock()
		if abort {
			return
		}
		cli := gc.Client
		if cli == nil {
			return
		}
		switch attempt {
		case 0:
			log.Warn().Msg("Receive stall detected, re-arming phone push subscription")
			if err := cli.SetActiveSession(ctx); err != nil {
				log.Err(err).Msg("Failed to set active session")
			}
		case 1:
			log.Warn().Msg("Receive stall persisted after setting active session, reconnecting")
			if err := cli.Reconnect(gc.Main.br.BackgroundCtx); err != nil {
				log.Err(err).Msg("Failed to reconnect")
			}
		case 2:
			log.Error().Msg("Receive stall persisted after reconnecting, giving up until next data receive check")
		}
	}
}

func markedUnreadTS(v *gmproto.Conversation) int64 {
	if v.Unread && v.MarkedUnreadTimestamp != 0 && v.MarkedUnreadTimestamp >= v.LastMessageTimestamp {
		return v.MarkedUnreadTimestamp
	}
	return 0
}

func (gc *GMClient) syncConversationMeta(v *gmproto.Conversation) (meta *conversationMeta, suspiciousUnmarkedSpam bool) {
	gc.conversationMetaLock.Lock()
	defer gc.conversationMetaLock.Unlock()
	var ok bool
	meta, ok = gc.conversationMeta[v.ConversationID]
	if !ok {
		meta = &conversationMeta{}
		gc.conversationMeta[v.ConversationID] = meta
	}
	if v.LastMessageTimestamp != 0 {
		meta.unread = v.Unread
		if !v.Unread {
			meta.readUpTo = v.LatestMessageID
			meta.readUpToTS = time.UnixMicro(v.LastMessageTimestamp)
		} else if meta.readUpTo == v.LatestMessageID {
			meta.readUpTo = ""
			meta.readUpToTS = time.Time{}
		}
	}
	switch v.Status {
	case gmproto.ConversationStatus_SPAM_FOLDER, gmproto.ConversationStatus_BLOCKED_FOLDER:
		if meta.markedSpamAt.IsZero() {
			meta.markedSpamAt = time.Now()
		}
	case gmproto.ConversationStatus_DELETED, gmproto.ConversationStatus_TRASH_FOLDER:
		// no-op
	default:
		suspiciousUnmarkedSpam = time.Since(meta.markedSpamAt) < 1*time.Minute
	}
	return
}

func (gc *GMClient) syncConversation(ctx context.Context, v *gmproto.Conversation, source string) {
	meta, suspiciousUnmarkedSpam := gc.syncConversationMeta(v)

	log := zerolog.Ctx(ctx).With().
		Str("action", "sync conversation").
		Str("conversation_id", v.ConversationID).
		Stringer("conversation_status", v.Status).
		Str("data_source", source).
		Logger()

	convCopy := proto.Clone(v).(*gmproto.Conversation)
	convCopy.LatestMessage = nil
	if suspiciousUnmarkedSpam {
		log.Debug().Any("conversation_data", convCopy).
			Msg("Dropping conversation update due to suspected race condition with spam flag")
		return
	}
	log.Debug().Any("conversation_data", convCopy).Msg("Got conversation update")
	switch v.Status {
	case gmproto.ConversationStatus_ACTIVE, gmproto.ConversationStatus_ARCHIVED, gmproto.ConversationStatus_KEEP_ARCHIVED:
		err := gc.deduplicateDM(ctx, v, jsontime.UMicroInt(v.LastMessageTimestamp))
		if errors.Is(err, errDontSyncConversation) {
			return
		} else if err != nil {
			log.Error().Err(err).Msg("Failed to deduplicate DM")
			return
		}
	}
	fromChatList := source == "sync"
	allowBackfill := fromChatList || time.Since(time.UnixMicro(v.LastMessageTimestamp)) > 5*time.Minute
	var gen uint64
	if allowBackfill {
		gc.conversationMetaLock.Lock()
		gen = meta.resyncGen.Add(1)
		if v.LastMessageTimestamp >= meta.newestConvTS {
			meta.newestConvTS = v.LastMessageTimestamp
			meta.newestGen.Store(gen)
		}
		gc.conversationMetaLock.Unlock()
	}
	predatesLogin := source == "event" && time.UnixMicro(v.LastMessageTimestamp).Before(gc.Meta.LoggedInAt.Time)
	if fromChatList {
		gc.syncConversationBackground(log.WithContext(ctx), v, meta, allowBackfill, predatesLogin, gen)
	} else {
		go gc.syncConversationBackground(log.WithContext(ctx), v, meta, allowBackfill, predatesLogin, gen)
	}
}

func (gc *GMClient) makeReadReceipt(v *gmproto.Conversation, meta *conversationMeta) *simplevent.Receipt {
	return &simplevent.Receipt{
		EventMeta: simplevent.EventMeta{
			Type:           bridgev2.RemoteEventReadReceipt,
			PortalKey:      gc.portalKeyForConv(v),
			Sender:         bridgev2.EventSender{IsFromMe: true},
			PostHandleFunc: clearMarkedUnread,
		},
		LastTarget: gc.MakeMessageID(meta.readUpTo),
		ReadUpTo:   meta.readUpToTS,
	}
}

type GMMarkUnread struct {
	simplevent.MarkUnread
	g         *GMClient
	Timestamp int64
}

var (
	_ bridgev2.RemotePreHandlerWithResult = (*GMMarkUnread)(nil)
	_ bridgev2.RemotePostHandler          = (*GMMarkUnread)(nil)
)

func (evt *GMMarkUnread) PreHandleWithResult(ctx context.Context, portal *bridgev2.Portal) *bridgev2.EventHandlingResult {
	if portal.Metadata.(*PortalMetadata).MarkedUnreadTS == evt.Timestamp {
		return &bridgev2.EventHandlingResultIgnored
	}
	return nil
}

func (evt *GMMarkUnread) PostHandleWithResult(ctx context.Context, portal *bridgev2.Portal, res bridgev2.EventHandlingResult) bridgev2.EventHandlingResult {
	if res.Success {
		portal.Metadata.(*PortalMetadata).MarkedUnreadTS = evt.Timestamp
		if err := portal.Save(ctx); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to save portal after bridging mark unread")
		}
	}
	return res
}

func clearMarkedUnread(ctx context.Context, portal *bridgev2.Portal) {
	meta := portal.Metadata.(*PortalMetadata)
	if meta.MarkedUnreadTS == 0 {
		return
	}
	meta.MarkedUnreadTS = 0
	if err := portal.Save(ctx); err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save portal after clearing mark unread")
	}
}

func (gc *GMClient) queueMarkUnread(v *gmproto.Conversation) {
	ts := markedUnreadTS(v)
	if ts == 0 {
		return
	}
	gc.Main.br.QueueRemoteEvent(gc.UserLogin, &GMMarkUnread{
		MarkUnread: simplevent.MarkUnread{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventMarkUnread,
				PortalKey: gc.portalKeyForConv(v),
				Sender:    bridgev2.EventSender{IsFromMe: true},
			},
			Unread: true,
		},
		g:         gc,
		Timestamp: ts,
	})
}

func (gc *GMClient) syncReadState(ctx context.Context, convs []*gmproto.Conversation) {
	markedRead := 0
	for _, conv := range convs {
		switch conv.Status {
		case gmproto.ConversationStatus_SPAM_FOLDER, gmproto.ConversationStatus_DELETED, gmproto.ConversationStatus_TRASH_FOLDER:
			continue
		}
		if cached, ok := gc.chatInfoCache.Get(conv.ConversationID); ok && cached.LastMessageTimestamp > conv.LastMessageTimestamp {
			continue
		}
		if conv.Unread {
			gc.syncConversationMeta(conv)
			gc.queueMarkUnread(conv)
			continue
		}
		gc.conversationMetaLock.Lock()
		existing, ok := gc.conversationMeta[conv.ConversationID]
		wasUnread := !ok || existing.unread
		gc.conversationMetaLock.Unlock()
		if !wasUnread {
			continue
		}
		meta, _ := gc.syncConversationMeta(conv)
		gc.Main.br.QueueRemoteEvent(gc.UserLogin, gc.makeReadReceipt(conv, meta))
		markedRead++
	}
	if markedRead > 0 {
		zerolog.Ctx(ctx).Debug().Int("count", markedRead).Msg("Marked chats read from conversation list")
	}
}

const maxQueuedMessagesPerConversation = 256

// trackQueuedMessage records a message the phone pushed that is on its way to the portal through
// messageQueue. The record is reset whenever pushed data may have been missed (pushStreamGen), so
// two recorded messages mean every message between them was pushed too.
func (gc *GMClient) trackQueuedMessage(convID, msgID string, ts int64) {
	gen := gc.pushStreamGen.Load()
	if convID == "" || msgID == "" || ts < gc.pushStreamStart.Load() {
		// Messages from before the gap may be re-pushed for status changes or reactions, which
		// doesn't mean the messages after them were pushed.
		return
	}
	gc.conversationMetaLock.Lock()
	defer gc.conversationMetaLock.Unlock()
	meta, ok := gc.conversationMeta[convID]
	if !ok {
		return
	}
	if meta.queuedMessageGen != gen {
		meta.queuedMessages = meta.queuedMessages[:0]
		meta.queuedMessageNext = 0
		meta.queuedMessageGen = gen
	}
	if slices.Contains(meta.queuedMessages, msgID) {
		return
	}
	if len(meta.queuedMessages) < maxQueuedMessagesPerConversation {
		meta.queuedMessages = append(meta.queuedMessages, msgID)
	} else {
		meta.queuedMessages[meta.queuedMessageNext] = msgID
		meta.queuedMessageNext = (meta.queuedMessageNext + 1) % maxQueuedMessagesPerConversation
	}
}

func (gc *GMClient) resetPushStream() {
	gc.pushStreamStart.Store(time.Now().UnixMicro())
	gc.pushStreamGen.Add(1)
}

// wereMessagesQueued checks that all the given messages were pushed since pushed data was last
// interrupted.
func (gc *GMClient) wereMessagesQueued(convID string, msgIDs ...string) bool {
	if convID == "" {
		return false
	}
	gen := gc.pushStreamGen.Load()
	gc.conversationMetaLock.Lock()
	defer gc.conversationMetaLock.Unlock()
	meta, ok := gc.conversationMeta[convID]
	if !ok || meta.queuedMessageGen != gen {
		return false
	}
	for _, msgID := range msgIDs {
		if msgID == "" || !slices.Contains(meta.queuedMessages, msgID) {
			return false
		}
	}
	return true
}

func (gc *GMClient) syncConversationBackground(ctx context.Context, v *gmproto.Conversation, meta *conversationMeta, allowBackfill, predatesLogin bool, gen uint64) {
	log := zerolog.Ctx(ctx)
	evt := &GMChatResync{
		g:             gc,
		Conv:          v,
		AllowBackfill: allowBackfill,
		predatesLogin: predatesLogin,
		meta:          meta,
		gen:           gen,
	}
	gc.Main.br.QueueRemoteEvent(gc.UserLogin, evt)
	switch v.Status {
	case gmproto.ConversationStatus_SPAM_FOLDER, gmproto.ConversationStatus_DELETED, gmproto.ConversationStatus_TRASH_FOLDER:
		// Don't send read/backfill events if the chat is being deleted
		return
	}
	gc.queueMarkUnread(v)
	var markReadEvt *simplevent.Receipt
	if !v.Unread && v.LastMessageTimestamp != 0 {
		markReadEvt = gc.makeReadReceipt(v, meta)
	}
	if !evt.AllowBackfill {
		backfillEvt := &GMChatResync{
			g:             gc,
			Conv:          v,
			AllowBackfill: true,
			OnlyBackfill:  true,
			meta:          meta,
			gen:           gen,
		}
		backfillCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		cancelPrev := meta.cancelPendingBackfill.Swap(&cancel)
		if cancelPrev != nil {
			(*cancelPrev)()
		}
		log.Debug().
			Str("latest_message_id", evt.Conv.LatestMessageID).
			Msg("Delaying missed forward backfill as latest message is new")
		go func() {
			select {
			case <-time.After(15 * time.Second):
			case <-backfillCtx.Done():
				log.Debug().
					Str("latest_message_id", evt.Conv.LatestMessageID).
					Msg("Backfill was cancelled by a newer backfill")
				return
			}
			gc.Main.br.QueueRemoteEvent(gc.UserLogin, backfillEvt)
			if markReadEvt != nil {
				gc.Main.br.QueueRemoteEvent(gc.UserLogin, markReadEvt)
			}
		}()
	} else if markReadEvt != nil {
		gc.Main.br.QueueRemoteEvent(gc.UserLogin, markReadEvt)
	}
}

var errDontSyncConversation = errors.New("conversation should not be synced")

func (gc *GMClient) bumpDMLastMessageTime(ctx context.Context, convID string, ts jsontime.UnixMicro) error {
	portalID := gc.MakePortalID(convID)
	gc.dmsLock.Lock()
	defer gc.dmsLock.Unlock()
	conv, ok := gc.dmsByConv[portalID]
	if !ok {
		return nil
	}
	if ts.After(conv.LastMessageTS.Time) {
		zerolog.Ctx(ctx).Trace().
			Str("action", "receive message").
			Str("phone_number", conv.PhoneNumber).
			Str("portal_id", string(portalID)).
			Time("last_message_ts", ts.Time).
			Msg("Bumping DM conversation last message timestamp")
		conv.LastMessageTS = ts
		return gc.Main.DB.DirectConversation.UpdateLastMessage(ctx, conv)
	}
	return nil
}

func (gc *GMClient) deduplicateDM(ctx context.Context, evt *gmproto.Conversation, lastMessageTS jsontime.UnixMicro) error {
	phoneNumber := getOtherUserPhone(evt)
	if phoneNumber == "" {
		return nil
	}
	portalKey := gc.MakePortalKey(evt.ConversationID)
	portalID := portalKey.ID
	log := zerolog.Ctx(ctx).With().
		Str("action", "deduplicate dm").
		Str("phone_number", phoneNumber).
		Str("portal_id", string(portalID)).
		Time("last_message_ts", lastMessageTS.Time).
		Logger()
	ctx = log.WithContext(ctx)
	gc.dmsLock.Lock()
	defer gc.dmsLock.Unlock()
	insertNewConv := func(extraTasks func(ctx context.Context) error, cacheClear func()) error {
		conv := &gmdb.DirectConversation{
			LoginID:       gc.UserLogin.ID,
			PhoneNumber:   phoneNumber,
			PortalID:      portalID,
			LastMessageTS: lastMessageTS,
		}
		err := gc.Main.br.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
			if extraTasks != nil {
				err := extraTasks(ctx)
				if err != nil {
					return err
				}
			}
			err := gc.Main.DB.DirectConversation.Insert(ctx, conv)
			if err != nil {
				return fmt.Errorf("failed to insert new DM conversation row: %w", err)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if cacheClear != nil {
			cacheClear()
		}
		gc.dmsByPhone[phoneNumber] = conv
		gc.dmsByConv[portalID] = conv
		return nil
	}
	byPhone := gc.dmsByPhone[phoneNumber]
	byID := gc.dmsByConv[portalID]
	if byPhone == nil && byID == nil {
		log.Debug().Msg("Storing new DM conversation")
		// Conversation not yet stored in DM mapping and no conflicts, store it
		return insertNewConv(nil, nil)
	} else if byPhone == byID {
		// Existing conversation, no conflicts, just bump the last message time
		if lastMessageTS.After(byPhone.LastMessageTS.Time) {
			log.Trace().
				Time("prev_last_message_ts", byPhone.LastMessageTS.Time).
				Msg("Bumping DM conversation last message timestamp")
			byPhone.LastMessageTS = lastMessageTS
			err := gc.Main.DB.DirectConversation.UpdateLastMessage(ctx, byPhone)
			if err != nil {
				return fmt.Errorf("failed to update last message time for DM conversation: %w", err)
			}
		} else {
			log.Trace().
				Time("prev_last_message_ts", byPhone.LastMessageTS.Time).
				Msg("Not bumping DM conversation last message timestamp")
		}
		return nil
	} else if byID == nil /*&& byPhone != nil*/ {
		if lastMessageTS.After(byPhone.LastMessageTS.Time) {
			sourceKey := networkid.PortalKey{
				ID:       byPhone.PortalID,
				Receiver: portalKey.Receiver,
			}
			res, _, err := gc.Main.br.ReIDPortal(ctx, sourceKey, portalKey)
			if err != nil {
				return fmt.Errorf("failed to re-ID %s to %s: %w", byPhone.PortalID, portalID, err)
			}
			log.Debug().
				Str("old_portal_id", string(byPhone.PortalID)).
				Time("old_last_message_ts", byPhone.LastMessageTS.Time).
				Stringer("result", res).
				Msg("Re-ID'd DM portal to match new conversation ID")
			return insertNewConv(func(ctx context.Context) error {
				err = gc.Main.DB.DirectConversation.Delete(ctx, byPhone)
				if err != nil {
					return fmt.Errorf("failed to delete old DM conversation row after conversation ID change: %w", err)
				}
				return nil
			}, func() {
				delete(gc.dmsByConv, byPhone.PortalID)
			})
		}
		log.Debug().
			Str("existing_portal_id", string(byPhone.PortalID)).
			Time("existing_last_message_ts", byPhone.LastMessageTS.Time).
			Msg("Cancelling portal sync as there's a newer phone number portal")
		return errDontSyncConversation
	} else if /*byID != nil &&*/ byPhone == nil {
		// This should probably never happen
		log.Warn().
			Str("old_phone_number", byID.PhoneNumber).
			Msg("Phone number of DM conversation changed")
		return insertNewConv(func(ctx context.Context) error {
			err := gc.Main.DB.DirectConversation.Delete(ctx, byID)
			if err != nil {
				return fmt.Errorf("failed to delete old DM conversation row after phone number change: %w", err)
			}
			return nil
		}, func() {
			delete(gc.dmsByPhone, byID.PhoneNumber)
		})
	} else /*if byID != nil && byPhone != nil*/ {
		// This should also not happen
		log.Warn().
			Str("old_phone_number", byID.PhoneNumber).
			Str("old_portal_id_of_new_phone", string(byPhone.PortalID)).
			Msg("Phone number of DM conversation changed and a conflicting conversation already exists")
		return insertNewConv(func(ctx context.Context) error {
			err := gc.Main.DB.DirectConversation.Delete(ctx, byID)
			if err != nil {
				return fmt.Errorf("failed to delete old DM conversation row after phone number change with conflict: %w", err)
			}
			err = gc.Main.DB.DirectConversation.Delete(ctx, byPhone)
			if err != nil {
				return fmt.Errorf("failed to delete conflicting DM conversation row after phone number change: %w", err)
			}
			return nil
		}, func() {
			delete(gc.dmsByPhone, byID.PhoneNumber)
			delete(gc.dmsByConv, byPhone.PortalID)
		})
	}
}

type GMChatResync struct {
	g    *GMClient
	Conv *gmproto.Conversation

	AllowBackfill bool
	OnlyBackfill  bool
	predatesLogin bool

	meta *conversationMeta
	gen  uint64
}

var (
	_ bridgev2.RemoteChatResyncWithInfo       = (*GMChatResync)(nil)
	_ bridgev2.RemoteChatResyncBackfill       = (*GMChatResync)(nil)
	_ bridgev2.RemoteChatResyncBackfillBundle = (*GMChatResync)(nil)
	_ bridgev2.RemoteChatDelete               = (*GMChatResync)(nil)
	_ bridgev2.RemoteEventThatMayCreatePortal = (*GMChatResync)(nil)
)

func (evt *GMChatResync) GetType() bridgev2.RemoteEventType {
	switch evt.Conv.GetStatus() {
	case gmproto.ConversationStatus_SPAM_FOLDER, gmproto.ConversationStatus_DELETED, gmproto.ConversationStatus_TRASH_FOLDER:
		return bridgev2.RemoteEventChatDelete
	case gmproto.ConversationStatus_ACTIVE, gmproto.ConversationStatus_ARCHIVED, gmproto.ConversationStatus_KEEP_ARCHIVED, gmproto.ConversationStatus_BLOCKED_FOLDER:
		return bridgev2.RemoteEventChatResync
	default:
		return bridgev2.RemoteEventUnknown
	}
}

func (evt *GMChatResync) ShouldCreatePortal() bool {
	if evt.OnlyBackfill {
		return false
	}
	if evt.Conv.Participants == nil || evt.Conv.LastMessageTimestamp == 0 {
		return false
	}
	switch evt.Conv.GetStatus() {
	case gmproto.ConversationStatus_ACTIVE, gmproto.ConversationStatus_ARCHIVED, gmproto.ConversationStatus_KEEP_ARCHIVED:
		// continue to other checks
	default:
		// Don't create portal for spam/blocked/deleted
		return false
	}
	return true
}

func (evt *GMChatResync) GetBundledBackfillData() any {
	if evt.AllowBackfill {
		return nil
	}
	return &backfillBundleData{LatestMessageID: evt.Conv.LatestMessageID}
}

func (evt *GMChatResync) GetPortalKey() networkid.PortalKey {
	return evt.g.portalKeyForConv(evt.Conv)
}

func (evt *GMChatResync) AddLogContext(c zerolog.Context) zerolog.Context {
	return c.
		Stringer("conversation_status", evt.Conv.GetStatus()).
		Bool("backfill_only_evt", evt.OnlyBackfill)
}

func (evt *GMChatResync) GetSender() bridgev2.EventSender {
	return bridgev2.EventSender{}
}

func (evt *GMChatResync) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	if evt.OnlyBackfill {
		return nil, nil
	}
	info, err := evt.g.wrapChatInfo(ctx, evt.Conv)
	if err == nil && evt.predatesLogin {
		info.UserLocal.DoneOnCreate = true
	}
	return info, err
}

func (evt *GMChatResync) CheckNeedsBackfill(ctx context.Context, latestMessage *database.Message) (bool, error) {
	if !evt.AllowBackfill {
		return false, nil
	} else if evt.meta != nil && evt.gen != 0 && evt.meta.newestGen.Load() != evt.gen {
		zerolog.Ctx(ctx).Debug().
			Str("conv_latest_message_id", evt.Conv.LatestMessageID).
			Msg("Not backfilling chat as a newer conversation update was received")
		return false, nil
	}
	needsBackfill := evt.Conv.LastMessageTimestamp != 0 && (latestMessage == nil ||
		(time.UnixMicro(evt.Conv.LastMessageTimestamp).After(latestMessage.Timestamp) &&
			evt.g.MakeMessageID(evt.Conv.LatestMessageID) != latestMessage.ID))
	if !needsBackfill {
		return false, nil
	} else if evt.OnlyBackfill && evt.meta != nil && latestMessage != nil && evt.g.latestMessagesWereQueued(evt.Conv, latestMessage) {
		// Both the newest bridged message and the chat's latest message were pushed without a gap
		// in between, so everything after the bridged one is already queued behind other events.
		// Fetching would block the portal until the phone answers, and the queued events bridge
		// the same messages anyway.
		zerolog.Ctx(ctx).Debug().
			Str("conv_latest_message_id", evt.Conv.LatestMessageID).
			Str("bridged_latest_message_id", string(latestMessage.ID)).
			Msg("Not backfilling chat as the missing messages were already received and are queued")
		return false, nil
	}
	logEvt := zerolog.Ctx(ctx).Debug().
		Int64("conv_last_message_ts", evt.Conv.LastMessageTimestamp).
		Str("conv_latest_message_id", evt.Conv.LatestMessageID)
	if latestMessage != nil {
		logEvt.Time("bridged_latest_message_ts", latestMessage.Timestamp).
			Str("bridged_latest_message_id", string(latestMessage.ID))
	}
	logEvt.Msg("Chat needs backfill")
	return true, nil
}

func (gc *GMClient) latestMessagesWereQueued(conv *gmproto.Conversation, latestMessage *database.Message) bool {
	bridgedLatestID, err := gc.ParseMessageID(latestMessage.ID)
	if err != nil {
		return false
	}
	return gc.wereMessagesQueued(conv.ConversationID, bridgedLatestID, conv.LatestMessageID)
}

func (evt *GMChatResync) DeleteOnlyForMe() bool {
	// All portals are already scoped to the user, so there's never a case where we're deleting a portal someone else is in
	return false
}
