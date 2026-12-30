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
	defer func() {
		if v := recover(); v != nil {
			zerolog.Ctx(ctx).
				Err(exerrors.RecoverToError(v)).
				Bytes(zerolog.ErrorStackFieldName, debug.Stack()).
				Msg("Conversation sync panicked")
		}
	}()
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
	gc.conversationListSuccessGen.Add(1)
	if !minimalSync {
		gc.fullConversationListSuccessGen.Add(1)
	}
	gc.resetMissedEventsBackoff(!minimalSync)
	log.Info().Int("count", len(convs)).Msg("Syncing conversations")
	var newestMessageTS time.Time
	if !lastDataReceived.IsZero() {
		for _, conv := range convs {
			lastMessageTS := time.UnixMicro(conv.GetLastMessageTimestamp())
			if lastMessageTS.After(newestMessageTS) {
				newestMessageTS = lastMessageTS
			}
			if lastMessageTS.After(lastDataReceived) {
				log.Warn().
					Time("last_message_ts", lastMessageTS).
					Time("last_data_received", lastDataReceived).
					Msg("Conversation's last message is newer than last data received time")
				minimalSync = false
				foundGap = true
			}
		}
	} else if minimalSync {
		log.Warn().Msg("Minimal sync called without last data received time")
	}
	if foundGap {
		gc.missedEventsLock.Lock()
		if newestMessageTS.After(gc.lastDataReceived) {
			// The sync below covers everything up to newestMessageTS, so advance the marker
			// to avoid re-detecting the same gap on the next stall check.
			gc.lastDataReceived = newestMessageTS
		}
		gc.missedEventsLock.Unlock()
	}
	if minimalSync {
		gc.syncReadState(ctx, convs)
		log.Debug().Msg("Minimal sync with no recent messages, not syncing conversations")
		return
	}
	gc.missedEventsLock.Lock()
	gc.missedEventsFullResyncPending = false
	gc.missedEventsLock.Unlock()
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

func (gc *GMClient) resyncAfterDataResume(ctx context.Context, lastDataReceived time.Time, minimalSync bool) {
	if minimalSync && lastDataReceived.IsZero() {
		return
	}
	gc.runInMessageOrder(func() {
		zerolog.Ctx(ctx).Debug().
			Time("last_data_received", lastDataReceived).
			Bool("minimal_sync", minimalSync).
			Msg("Data resumed after quiet period, checking for missed events")
		gc.syncMissedEvents(ctx, lastDataReceived, minimalSync)
	})
}

func (gc *GMClient) endPushThrottle(ctx context.Context, fallbackAnchor time.Time) {
	gc.resetPushStream()
	gc.pushThrottled.Store(false)
	gc.lastPushThrottleEnd = time.Now()
	anchor := gc.pushThrottleAnchor
	if anchor.IsZero() || (!fallbackAnchor.IsZero() && fallbackAnchor.Before(anchor)) {
		anchor = fallbackAnchor
	}
	gc.pushThrottleStarted = time.Time{}
	gc.pushThrottleAnchor = time.Time{}
	gc.resyncAfterPushThrottle(ctx, anchor)
	go gc.resyncChatsWithPendingSends(context.WithoutCancel(ctx))
}

func (gc *GMClient) resyncAfterPushThrottle(ctx context.Context, anchor time.Time) {
	if anchor.IsZero() {
		return
	}
	gc.runInMessageOrder(func() {
		zerolog.Ctx(ctx).Debug().
			Time("last_data_received", anchor).
			Msg("Push throttling ended, checking for missed events")
		gc.syncMissedEvents(ctx, anchor, true)
	})
}

const (
	missedEventsRetryInitialBackoff = 2 * time.Minute
	missedEventsRetryMaxBackoff     = 30 * time.Minute
)

func (gc *GMClient) resetMissedEventsBackoff(clearFullResyncPending bool) {
	gc.missedEventsLock.Lock()
	gc.missedEventsRetryAfter = time.Time{}
	gc.missedEventsFailStreak = 0
	gc.missedEventsAccountChanged = false
	if clearFullResyncPending {
		gc.missedEventsFullResyncPending = false
	}
	gc.missedEventsLock.Unlock()
}

func (gc *GMClient) consumeDataResume(now, dataTS time.Time) (anchor time.Time, minimalSync bool, shouldResync bool) {
	gc.missedEventsLock.Lock()
	defer gc.missedEventsLock.Unlock()
	if !gc.noDataReceivedRecently && !gc.missedEventsFullResyncPending {
		if dataTS.After(gc.lastDataReceived) {
			gc.lastDataReceived = dataTS
		}
		return time.Time{}, true, false
	}
	if !gc.missedEventsRetryAfter.IsZero() && now.Before(gc.missedEventsRetryAfter) {
		return time.Time{}, true, false
	}
	anchor = gc.lastDataReceived
	minimalSync = !gc.missedEventsFullResyncPending
	gc.noDataReceivedRecently = false
	gc.missedEventsFullResyncPending = false
	if dataTS.After(gc.lastDataReceived) {
		gc.lastDataReceived = dataTS
	}
	return anchor, minimalSync, true
}

func (gc *GMClient) recordMissedEventsFailure(startGen, startFullGen uint64, lastDataReceived time.Time, minimalSync bool, err error) {
	gc.missedEventsLock.Lock()
	defer gc.missedEventsLock.Unlock()
	if gc.conversationListSuccessGen.Load() != startGen {
		if !minimalSync && gc.fullConversationListSuccessGen.Load() == startFullGen {
			gc.missedEventsFullResyncPending = true
			if !lastDataReceived.IsZero() {
				gc.noDataReceivedRecently = true
				if gc.lastDataReceived.IsZero() || lastDataReceived.Before(gc.lastDataReceived) {
					gc.lastDataReceived = lastDataReceived
				}
			}
		}
		return
	}
	if !errors.Is(err, libgm.ErrConnectionClosed) && !errors.Is(err, libgm.ErrClientIsNil) {
		gc.missedEventsFailStreak++
		backoff := min(missedEventsRetryInitialBackoff<<min(gc.missedEventsFailStreak-1, 4), missedEventsRetryMaxBackoff)
		gc.missedEventsRetryAfter = time.Now().Add(backoff)
		if errors.Is(err, libgm.ErrResponseWasAccountChange) {
			gc.missedEventsAccountChanged = true
		}
	}
	if !minimalSync {
		gc.missedEventsFullResyncPending = true
	}
	if lastDataReceived.IsZero() {
		return
	}
	gc.noDataReceivedRecently = true
	if gc.lastDataReceived.IsZero() || lastDataReceived.Before(gc.lastDataReceived) {
		gc.lastDataReceived = lastDataReceived
	}
}

func (gc *GMClient) syncConversationsWithBackoff(ctx context.Context, lastDataReceived time.Time, minimalSync bool) {
	gc.missedEventsLock.Lock()
	inBackoff := !gc.missedEventsRetryAfter.IsZero() && time.Now().Before(gc.missedEventsRetryAfter)
	gc.missedEventsLock.Unlock()
	if inBackoff {
		return
	}
	startGen := gc.conversationListSuccessGen.Load()
	startFullGen := gc.fullConversationListSuccessGen.Load()
	if _, err := gc.SyncConversations(ctx, lastDataReceived, minimalSync); err != nil {
		gc.recordMissedEventsFailure(startGen, startFullGen, time.Time{}, minimalSync, err)
	}
}

func (gc *GMClient) syncMissedEvents(ctx context.Context, lastDataReceived time.Time, minimalSync bool) {
	gc.missedEventsLock.Lock()
	inBackoff := !gc.missedEventsRetryAfter.IsZero() && time.Now().Before(gc.missedEventsRetryAfter)
	if inBackoff && (minimalSync || gc.missedEventsAccountChanged) {
		if !minimalSync {
			gc.missedEventsFullResyncPending = true
		}
		if !lastDataReceived.IsZero() {
			gc.noDataReceivedRecently = true
			if gc.lastDataReceived.IsZero() || lastDataReceived.Before(gc.lastDataReceived) {
				gc.lastDataReceived = lastDataReceived
			}
		}
		gc.missedEventsLock.Unlock()
		return
	}
	if gc.missedEventsFullResyncPending {
		minimalSync = false
		gc.missedEventsFullResyncPending = false
	}
	gc.missedEventsLock.Unlock()
	startGen := gc.conversationListSuccessGen.Load()
	startFullGen := gc.fullConversationListSuccessGen.Load()
	if _, err := gc.SyncConversations(ctx, lastDataReceived, minimalSync); err != nil {
		gc.recordMissedEventsFailure(startGen, startFullGen, lastDataReceived, minimalSync, err)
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
	if cli == nil {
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
func (gc *GMClient) recoverReceiveStall(ctx context.Context) {
	if !gc.Main.Config.HackyStallDetect || !gc.stallRecoveryRunning.CompareAndSwap(false, true) {
		return
	}
	defer gc.stallRecoveryRunning.Store(false)
	log := gc.UserLogin.Log.With().Str("action", "receive stall recovery").Logger()
	ctx = log.WithContext(ctx)
	delay := stallRecoveryInitialDelay
	for attempt := range 3 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
		delay = stallRecoveryRecheckDelay
		cli := gc.Client
		if cli == nil || !gc.ready || !gc.PhoneResponding || gc.browserInactiveType != "" {
			return
		}
		gc.missedEventsLock.Lock()
		noData := gc.noDataReceivedRecently
		anchor := gc.lastDataReceived
		accountChangedInBackoff := gc.missedEventsAccountChanged && !gc.missedEventsRetryAfter.IsZero() && time.Now().Before(gc.missedEventsRetryAfter)
		gc.missedEventsLock.Unlock()
		if !noData {
			log.Debug().Msg("Data started flowing again, no stall recovery needed")
			return
		}
		if anchor.IsZero() || accountChangedInBackoff {
			return
		}
		startGen := gc.conversationListSuccessGen.Load()
		startFullGen := gc.fullConversationListSuccessGen.Load()
		foundGap, err := gc.SyncConversations(ctx, anchor, true)
		if err != nil {
			gc.recordMissedEventsFailure(startGen, startFullGen, time.Time{}, true, err)
			return
		}
		if !foundGap {
			log.Debug().Int("attempt", attempt).Msg("No receive stall detected")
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
