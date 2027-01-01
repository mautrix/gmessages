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
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exmime"
	"go.mau.fi/util/exslices"
	"go.mau.fi/util/ffmpeg"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/ptr"
	"golang.org/x/exp/maps"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

func (gc *GMClient) handleGMEvent(rawEvt any) {
	// Note: this is called synchronously and must not block on any requests to Google Messages.

	log := gc.UserLogin.Log.With().
		Str("action", "handle gmessages event").
		Type("event_type", rawEvt).
		Logger()
	start := time.Now()
	defer func() {
		if time.Since(start) > 5*time.Second {
			log.Warn().Time("started_at", start).Msg("Handling event took long")
		}
	}()
	ctx := log.WithContext(context.TODO())
	switch evt := rawEvt.(type) {
	case *events.ListenFatalError:
		if !gc.invalidateSessionIfCredentialError(ctx, evt.Error) {
			gc.UserLogin.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateUnknownError,
				Error:      GMFatalError,
				Info:       map[string]any{"go_error": evt.Error.Error()},
			})
		}
	case *events.ListenTemporaryError:
		gc.resetPushStream()
		gc.longPollingError = evt.Error
		gc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateTransientDisconnect,
			Error:      GMListenError,
			Info:       map[string]any{"go_error": evt.Error.Error()},
		})
	case *events.ListenRecovered:
		gc.resetPushStream()
		gc.longPollingError = nil
		go gc.checkPairedPhone()
		gc.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
	case *events.PhoneNotResponding:
		gc.PhoneResponding.Store(false)
		gc.cancelFullMediaRequests(false)
		go gc.checkPairedPhone()
		gc.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
	case *events.PhoneRespondingAgain:
		gc.PhoneResponding.Store(true)
		gc.replayDeferredFullMediaRequests()
		gc.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
	case *events.HackySetActiveMayFail:
		go gc.hackyResetActive()
	case *events.PingFailed:
		if errors.Is(evt.Error, events.ErrRequestedEntityNotFound) {
			go gc.invalidateSession(ctx, status.BridgeState{
				StateEvent: status.StateBadCredentials,
				Error:      GMUnpaired404,
				UserAction: status.UserActionRelogin,
				Info: map[string]any{
					"go_error": evt.Error.Error(),
				},
			}, true, false)
		} else if evt.ErrorCount > 1 {
			gc.UserLogin.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateTransientDisconnect,
				Error:      GMPingFailed,
				Info:       map[string]any{"go_error": evt.Error.Error()},
			})
		} else {
			log.Debug().Msg("Not sending bridge state for first ping fail")
		}
	case *gmproto.RevokePairData:
		log.Info().Any("revoked_device", evt.GetRevokedDevice()).Msg("Got pair revoked event")
		go gc.invalidateSession(ctx, status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      GMUnpaired,
			UserAction: status.UserActionRelogin,
		}, true, false)
		//go gc.sendMarkdownBridgeAlert(ctx, true, "Unpaired from Google Messages. Log in again to continue using the bridge.")
	case *events.GaiaLoggedOut:
		log.Info().Msg("Got gaia logout event")
		go func() {
			state := status.BridgeState{
				StateEvent: status.StateBadCredentials,
				Error:      GMUnpaired,
				UserAction: status.UserActionRelogin,
			}
			hasOtherPhone, err := gc.Client.HasOtherGaiaPhone(ctx)
			if err != nil {
				log.Err(err).Msg("Failed to check for other phones after gaia logout")
			} else if hasOtherPhone {
				log.Info().Msg("Another phone is registered on the Google account")
				state.Error = GMUnpairedOtherPhone
			}
			gc.invalidateSession(ctx, state, true, false)
		}()
		//go gc.sendMarkdownBridgeAlert(ctx, true, "Unpaired from Google Messages. Log in again to continue using the bridge.")
	case *events.AuthTokenRefreshed:
		go func() {
			err := gc.UserLogin.Save(ctx)
			if err != nil {
				log.Err(err).Msg("Failed to update session in database")
			}
		}()
	case *events.CookiesUpdated:
		go gc.saveCookies(ctx)
	case *gmproto.Conversation:
		gc.chatInfoCache.Set(evt.ConversationID, evt)
		if gc.noDataReceivedRecently {
			gc.resetPushStream()
			gc.resyncAfterDataResume(ctx, gc.lastDataReceived)
		}
		gc.noDataReceivedRecently = false
		gc.lastDataReceived = time.Now()
		gc.syncConversation(ctx, evt, "event")
	//case *gmproto.Message:
	case *libgm.WrappedMessage:
		if gc.pushThrottled.Load() && time.Since(gc.pushThrottleStarted) > pushThrottleDrainGrace {
			gc.endPushThrottle(ctx, gc.lastDataReceived)
		} else if gc.noDataReceivedRecently {
			gc.resetPushStream()
			gc.resyncAfterDataResume(ctx, gc.lastDataReceived)
		}
		gc.noDataReceivedRecently = false
		gc.lastDataReceived = time.Now()
		if evt.GetTimestamp() > gc.lastDataReceived.UnixMicro() {
			gc.lastDataReceived = time.UnixMicro(evt.GetTimestamp())
		}
		log.Debug().
			Str("conversation_id", evt.GetConversationID()).
			Str("participant_id", evt.GetParticipantID()).
			Str("message_id", evt.GetMessageID()).
			Str("message_status", evt.GetMessageStatus().GetStatus().String()).
			Int64("message_ts", evt.GetTimestamp()).
			Int64("message_type", evt.GetType()).
			Str("tmp_id", evt.GetTmpID()).
			Bool("is_old", evt.IsOld).
			Msg("Received message")
		if isCompletedMessageStatus(evt.GetMessageStatus().GetStatus()) {
			err := gc.bumpDMLastMessageTime(ctx, evt.GetConversationID(), jsontime.UMicroInt(evt.GetTimestamp()))
			if err != nil {
				log.Err(err).Msg("Failed to bump DM last message time")
			}
		}
		if evt.GetMessageStatus().GetStatus() == gmproto.MessageStatusType_MESSAGE_DELETED &&
			(gc.syncingMobileDatabase.Load() || gc.syncingConversations.Load()) {
			log.Debug().
				Str("conversation_id", evt.GetConversationID()).
				Str("message_id", evt.GetMessageID()).
				Bool("syncing_mobile_database", gc.syncingMobileDatabase.Load()).
				Bool("syncing_conversations", gc.syncingConversations.Load()).
				Msg("Ignoring MESSAGE_DELETED during resync")
		} else {
			// There's an extra layer of queueing because QueueRemoteEvent calls some methods on MessageEvent,
			// which may need to fetch conversations from the phone (to get the stable ID).
			gc.trackQueuedMessage(evt.GetConversationID(), evt.GetMessageID(), evt.GetTimestamp())
			if !gc.runInMessageOrder(func() {
				gc.deduplicateDMBeforePortalCreation(ctx, evt)
				gc.Main.br.QueueRemoteEvent(gc.UserLogin, &MessageEvent{
					WrappedMessage: evt,
					g:              gc,
				})
			}) {
				log.Warn().
					Str("conversation_id", evt.GetConversationID()).
					Str("message_id", evt.GetMessageID()).
					Msg("Message queue is full, messages may be out of order")
			}
		}
	case *gmproto.TypingData:
		timeout := 15 * time.Second
		if evt.Type == gmproto.TypingTypes_STOPPED_TYPING {
			timeout = 0
		}
		noFetchCtx := context.WithValue(ctx, contextKeyNoFetch, true)
		chatInfo := gc.getChatInfoWithFetch(noFetchCtx, evt.ConversationID)
		if chatInfo == nil {
			log.Debug().
				Str("conversation_id", evt.GetConversationID()).
				Str("number", evt.GetUser().GetNumber()).
				Msg("Didn't find conversation info to find participant ID for typing notification")
			return
		}
		participantID := getPhoneNumberParticipantID(chatInfo, evt.GetUser().GetNumber())
		if participantID == "" {
			log.Debug().
				Str("conversation_id", evt.GetConversationID()).
				Str("number", evt.GetUser().GetNumber()).
				Msg("Didn't find participant ID for typing notification")
			return
		}
		gc.Main.br.QueueRemoteEvent(gc.UserLogin, &simplevent.Typing{
			EventMeta: simplevent.EventMeta{
				Type: bridgev2.RemoteEventTyping,
				LogContext: func(c zerolog.Context) zerolog.Context {
					return c.
						Str("conversation_id", evt.GetConversationID()).
						Str("participant_id", participantID).
						Str("number", evt.GetUser().GetNumber())
				},
				PortalKey: gc.PortalKeyForConversation(noFetchCtx, evt.ConversationID),
				Sender:    gc.makeEventSender(noFetchCtx, "", participantID, false, false),
			},
			Timeout: timeout,
			Type:    bridgev2.TypingTypeText,
		})
	case *gmproto.UserAlertEvent:
		gc.handleUserAlert(ctx, evt)
	case *gmproto.Settings:
		// Don't reset last data received until a BROWSER_ACTIVE event if there hasn't been data recently,
		// otherwise the resync won't have the right timestamp.
		if !gc.noDataReceivedRecently {
			gc.lastDataReceived = time.Now()
		}
		gc.handleSettings(ctx, evt)
	case *events.AccountChange:
		gc.handleAccountChange(ctx, evt)
	case *events.NoDataReceived:
		gc.resetPushStream()
		gc.noDataReceivedRecently = true
		go gc.recoverReceiveStall(ctx)
	case *events.PairSuccessful:
		log.Warn().Any("data", evt).Msg("Unexpected pair successful event")
	default:
		log.Trace().Any("data", evt).Type("data_type", evt).Msg("Unknown event")
	}
}

func (gc *GMClient) handleMessageQueue(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	if prevCancel := gc.stopMessageQueue.Swap(&cancel); prevCancel != nil {
		(*prevCancel)()
	}
	defer cancel()

	for {
		select {
		case <-ctx.Done():
			return
		case fn := <-gc.messageQueue:
			fn()
		}
	}
}

func (gc *GMClient) runInMessageOrder(fn func()) (inOrder bool) {
	select {
	case gc.messageQueue <- fn:
		return true
	default:
		go func() {
			gc.messageQueue <- fn
		}()
		return false
	}
}

func (gc *GMClient) deduplicateDMBeforePortalCreation(ctx context.Context, msg *libgm.WrappedMessage) {
	switch msg.GetMessageStatus().GetStatus() {
	case gmproto.MessageStatusType_INCOMING_COMPLETE, gmproto.MessageStatusType_OUTGOING_COMPLETE,
		gmproto.MessageStatusType_OUTGOING_DELIVERED, gmproto.MessageStatusType_OUTGOING_DISPLAYED:
	default:
		return
	}
	portalKey := gc.MakePortalKey(msg.GetConversationID())
	gc.dmsLock.Lock()
	_, isKnownDM := gc.dmsByConv[portalKey.ID]
	gc.dmsLock.Unlock()
	if isKnownDM {
		return
	}
	log := gc.UserLogin.Log.With().
		Str("action", "deduplicate dm before portal creation").
		Str("conversation_id", msg.GetConversationID()).
		Str("message_id", msg.GetMessageID()).
		Logger()
	ctx = log.WithContext(ctx)
	portal, err := gc.Main.br.GetExistingPortalByKey(ctx, portalKey)
	if err != nil {
		log.Err(err).Msg("Failed to check if portal exists")
		return
	} else if portal != nil && portal.MXID != "" {
		return
	}
	conv := gc.getChatInfoWithFetch(ctx, msg.GetConversationID())
	if conv == nil {
		return
	}
	switch conv.GetStatus() {
	case gmproto.ConversationStatus_ACTIVE, gmproto.ConversationStatus_ARCHIVED, gmproto.ConversationStatus_KEEP_ARCHIVED:
	default:
		return
	}
	err = gc.deduplicateDM(ctx, conv, jsontime.UMicroInt(max(conv.GetLastMessageTimestamp(), msg.GetTimestamp())))
	if err != nil && !errors.Is(err, errDontSyncConversation) {
		log.Err(err).Msg("Failed to deduplicate DM")
	}
}
func (gc *GMClient) handleAccountChange(ctx context.Context, v *events.AccountChange) {
	log := zerolog.Ctx(ctx)
	log.Debug().
		Str("account", v.GetAccount()).
		Bool("enabled", v.GetEnabled()).
		Bool("fake", v.IsFake).
		Msg("Got account change event")
	gc.SwitchedToGoogleLogin = v.GetEnabled() || v.IsFake
	if !v.IsFake {
		if gc.SwitchedToGoogleLogin {
			//go gc.sendMarkdownBridgeAlert(ctx, true, "Switched to Google account pairing, please switch back or relogin with `login-google`.")
		} else {
			//go gc.sendMarkdownBridgeAlert(ctx, false, "Switched back to QR pairing, bridge should be reconnected")
			// Assume connection is ready now even if it wasn't before
			gc.ready = true
		}
	}
	gc.sendConnectedIfChanged()
}

func (gc *GMClient) handleUserAlert(ctx context.Context, v *gmproto.UserAlertEvent) {
	log := zerolog.Ctx(ctx)
	log.Debug().Str("alert_type", v.GetAlertType().String()).Msg("Got user alert event")
	becameInactive := false
	// Don't reset last data received until a BROWSER_ACTIVE event if there hasn't been data recently,
	// otherwise the resync won't have the right timestamp.
	prevLastDataReceived := gc.lastDataReceived
	if !gc.noDataReceivedRecently && v.GetAlertType() != gmproto.AlertType_PUSH_THROTTLE_STARTED && v.GetAlertType() != gmproto.AlertType_PUSH_THROTTLE_ENDED {
		gc.lastDataReceived = time.Now()
	}
	switch v.GetAlertType() {
	case gmproto.AlertType_BROWSER_INACTIVE:
		gc.resetPushStream()
		gc.browserInactiveType = GMBrowserInactive
		becameInactive = true
		if lastSetActive := gc.lastAggressiveSetActive.Load(); lastSetActive != 0 && time.Since(time.Unix(0, lastSetActive)) < aggressiveSetActiveTakeoverWindow {
			gc.aggressiveSetActiveStreak.Add(1)
		} else {
			gc.aggressiveSetActiveStreak.Store(0)
		}
	case gmproto.AlertType_BROWSER_ACTIVE:
		gc.resetPushStream()
		wasInactive := gc.browserInactiveType != "" || !gc.ready
		gc.browserInactiveType = ""
		gc.ready = true
		newSessionID := gc.Client.CurrentSessionID()
		sessionIDChanged := gc.sessionID != newSessionID
		if sessionIDChanged || wasInactive || gc.noDataReceivedRecently {
			log.Debug().
				Str("old_session_id", gc.sessionID).
				Str("new_session_id", newSessionID).
				Bool("was_inactive", wasInactive).
				Bool("had_no_data_received", gc.noDataReceivedRecently).
				Time("last_data_received", gc.lastDataReceived).
				Msg("Session ID changed for browser active event, resyncing")
			gc.sessionID = newSessionID
			lastDataReceived, minimalSync := gc.lastDataReceived, !sessionIDChanged && !wasInactive
			gc.runInMessageOrder(func() {
				gc.syncMissedEvents(ctx, lastDataReceived, minimalSync)
			})
			//go gc.sendMarkdownBridgeAlert(ctx, false, "Connected to Google Messages")
		} else {
			log.Debug().
				Str("session_id", gc.sessionID).
				Bool("was_inactive", wasInactive).
				Bool("had_no_data_received", gc.noDataReceivedRecently).
				Time("last_data_received", gc.lastDataReceived).
				Msg("Session ID didn't change for browser active event, not resyncing")
			if !gc.syncingConversations.Load() && time.Since(time.UnixMilli(gc.lastConversationList.Load())) > browserActiveReadSyncInterval {
				log.Debug().Msg("Syncing read state from conversation list")
				lastDataReceived := gc.lastDataReceived
				gc.runInMessageOrder(func() {
					gc.SyncConversations(ctx, lastDataReceived, true)
				})
			}
		}
		gc.noDataReceivedRecently = false
		gc.lastDataReceived = time.Now()
	case gmproto.AlertType_MOBILE_DATABASE_SYNC_STARTED:
		log.Debug().Msg("Mobile database sync started")
		gc.syncingMobileDatabase.Store(true)
	case gmproto.AlertType_MOBILE_DATABASE_SYNC_COMPLETE:
		gc.syncingMobileDatabase.Store(false)
		log.Debug().Msg("Making minimal sync due to mobile database sync complete event")
		lastDataReceived := gc.lastDataReceived
		gc.runInMessageOrder(func() {
			gc.SyncConversations(ctx, lastDataReceived, true)
		})
	case gmproto.AlertType_BROWSER_INACTIVE_FROM_TIMEOUT:
		gc.resetPushStream()
		gc.browserInactiveType = GMBrowserInactiveTimeout
		becameInactive = true
		gc.aggressiveSetActiveStreak.Store(0)
	case gmproto.AlertType_BROWSER_INACTIVE_FROM_INACTIVITY:
		gc.resetPushStream()
		gc.browserInactiveType = GMBrowserInactiveInactivity
		becameInactive = true
		gc.aggressiveSetActiveStreak.Store(0)
	case gmproto.AlertType_MOBILE_DATA_CONNECTION:
		gc.mobileData = true
	case gmproto.AlertType_MOBILE_WIFI_CONNECTION:
		gc.mobileData = false
	case gmproto.AlertType_MOBILE_BATTERY_LOW:
		gc.batteryLow = true
		if time.Since(gc.batteryLowAlertSent) > 30*time.Minute {
			//go gc.sendMarkdownBridgeAlert(ctx, true, "Your phone's battery is low")
			gc.batteryLowAlertSent = time.Now()
		}
	case gmproto.AlertType_MOBILE_BATTERY_RESTORED:
		gc.batteryLow = false
		if !gc.batteryLowAlertSent.IsZero() {
			//go gc.sendMarkdownBridgeAlert(ctx, false, "Phone battery restored")
			gc.batteryLowAlertSent = time.Time{}
		}
	case gmproto.AlertType_PUSH_THROTTLE_STARTED:
		gc.resetPushStream()
		gc.pushThrottled.Store(true)
		gc.pushThrottleStarted = time.Now()
		if gc.pushThrottleAnchor.IsZero() {
			gc.pushThrottleAnchor = prevLastDataReceived
		}
		return
	case gmproto.AlertType_PUSH_THROTTLE_ENDED:
		if !gc.pushThrottled.Load() && !gc.lastPushThrottleEnd.IsZero() && time.Since(gc.lastPushThrottleEnd) < pushThrottleDrainGrace {
			return
		}
		gc.endPushThrottle(ctx, prevLastDataReceived)
		return
	default:
		return
	}
	if becameInactive {
		if gc.Main.Config.AggressiveReconnect {
			go gc.aggressiveSetActive(int(gc.aggressiveSetActiveStreak.Load()))
		} /* else {
			go gc.sendMarkdownBridgeAlert(ctx, true, "Google Messages was opened in another browser. Use `set-active` to reconnect the bridge.")
		}*/
	}
	gc.sendConnectedIfChanged()
}

const (
	aggressiveSetActiveTakeoverWindow = 2 * time.Minute
	maxAggressiveSetActiveBackoff     = 30 * time.Minute
)

func (gc *GMClient) aggressiveSetActive(takeoverStreak int) {
	gen := gc.aggressiveSetActiveGen.Add(1)
	sleepTimes := []time.Duration{5 * time.Second, 10 * time.Second, 30 * time.Second}
	if takeoverStreak > 0 {
		sleepTimes[0] = min(sleepTimes[0]<<min(takeoverStreak, 10), maxAggressiveSetActiveBackoff)
		gc.UserLogin.Log.Warn().
			Int("takeover_streak", takeoverStreak).
			Stringer("backoff", sleepTimes[0]).
			Msg("Another browser keeps taking over the session, backing off before reactivating")
	}
	for _, sleep := range sleepTimes {
		gc.UserLogin.Log.Info().
			Int("sleep_seconds", int(sleep.Seconds())).
			Msg("Aggressively reactivating bridge session after sleep")
		time.Sleep(sleep)
		if gc.aggressiveSetActiveGen.Load() != gen {
			return
		}
		if gc.browserInactiveType == "" {
			gc.UserLogin.Log.Info().Msg("Bridge session became active on its own, not reactivating")
			return
		}
		gc.UserLogin.Log.Info().Msg("Now reactivating bridge session")
		err := gc.Client.SetActiveSession(gc.UserLogin.Log.WithContext(context.TODO()))
		if err != nil {
			gc.UserLogin.Log.Warn().Err(err).Msg("Failed to set self as active session")
		} else {
			gc.lastAggressiveSetActive.Store(time.Now().UnixNano())
			return
		}
	}
}

// mergeSettings folds a settings event into the stored settings, skipping non-present optional fields
func mergeSettings(old UserSettings, settings *gmproto.Settings) UserSettings {
	rcs := settings.GetRCSSettings()
	merged := UserSettings{
		SettingsReceived:    true,
		RCSEnabled:          rcs.GetIsEnabled(),
		ReadReceipts:        rcs.GetSendReadReceipts(),
		TypingNotifications: rcs.GetShowTypingIndicators(),
		IsDefaultSMSApp:     old.IsDefaultSMSApp,
		PushNotifications:   old.PushNotifications,
	}
	if rcs != nil && rcs.IsDefaultSMSApp != nil {
		merged.IsDefaultSMSApp = ptr.Ptr(rcs.GetIsDefaultSMSApp())
	}
	if opCodeData := settings.GetOpCodeData(); opCodeData != nil && opCodeData.PushEnabled != nil {
		merged.PushNotifications = ptr.Ptr(opCodeData.GetPushEnabled())
	}
	return merged
}

func (gc *GMClient) handleSettings(ctx context.Context, settings *gmproto.Settings) {
	gc.phoneHasNoSIM.Store(!slices.ContainsFunc(settings.SIMCards, func(sim *gmproto.SIMCard) bool {
		return sim.GetSIMData().GetInt1() != -1
	}))
	log := zerolog.Ctx(ctx)
	changed := false
	if gc.Meta.Session != nil && gc.Meta.Session.IsGoogleAccount() {
		changed = gc.Meta.SetPhoneDeviceID(settings.GetRCSSettings().GetUnknownUUID1())
	}
	if settings.SIMCards != nil {
		if gc.Meta.SetSIMs(settings.SIMCards) {
			changed = true
		}
		newSettings := mergeSettings(gc.Meta.Settings, settings)
		if !gc.Meta.Settings.Equal(newSettings) {
			gc.Meta.Settings = newSettings
			changed = true
		}
	}
	if changed {
		log.Debug().
			Any("sims", gc.Meta.GetSIMs()).
			Any("rcs_settings", gc.Meta.Settings).
			Str("phone_device_id", gc.Meta.GetPhoneDeviceID()).
			Msg("Settings changed, saving")
		err := gc.UserLogin.Save(ctx)
		if err != nil {
			log.Err(err).Msg("Failed to save SIM details")
		}
		if settings.SIMCards != nil {
			gc.sendConnectedIfChanged()
		}
	}
}

// invalidateSessionIfCredentialError invalidates the session and sends a BAD_CREDENTIALS state if err means the
// pairing or cookies are no longer valid.
func (gc *GMClient) invalidateSessionIfCredentialError(ctx context.Context, err error) bool {
	state := status.BridgeState{
		StateEvent: status.StateBadCredentials,
		UserAction: status.UserActionRelogin,
		Info:       map[string]any{"go_error": err.Error()},
	}
	var httpErr events.HTTPError
	switch {
	case errors.Is(err, events.ErrRequestedEntityNotFound):
		state.Error = GMUnpaired404
		go gc.invalidateSession(ctx, state, true, false)
	case errors.Is(err, libgm.ErrPairingKeysRejected):
		state.Error = GMUnpairedKeysRejected
		go gc.invalidateSession(ctx, state, true, false)
	case errors.Is(err, events.ErrInvalidCredentials):
		state.Error = GMLoggedOutInvalidCreds
		go gc.invalidateSession(ctx, state, false, true)
	case errors.Is(err, libgm.ErrPairingPermissionDenied):
		state.Error = GMUnpaired403
		go gc.invalidateSession(ctx, state, true, false)
	case errors.As(err, &httpErr) && httpErr.Action == "polling" && httpErr.Resp.StatusCode == http.StatusUnauthorized:
		state.Error = GMLoggedOut401
		if sess := gc.Meta.Session; sess != nil && isWorkspaceEmail(sess.Mobile.GetSourceID()) {
			state.Error = GMLoggedOutWorkspaceSession
		}
		go gc.invalidateSession(ctx, state, false, true)
	default:
		return false
	}
	return true
}

func isWorkspaceEmail(email string) bool {
	_, domain, ok := strings.Cut(strings.ToLower(email), "@")
	return ok && domain != "gmail.com" && domain != "googlemail.com"
}

func (gc *GMClient) saveCookies(ctx context.Context) {
	gc.cookieLock.Lock()
	defer gc.cookieLock.Unlock()
	if sess, cli := gc.Meta.Session, gc.Client; sess == nil || !sess.HasCookies() || cli == nil || cli.AuthData != sess {
		zerolog.Ctx(ctx).Debug().Msg("Not saving updated cookies of a client that is no longer active")
		return
	}
	if err := gc.UserLogin.Save(ctx); err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save updated cookies")
	} else {
		zerolog.Ctx(ctx).Debug().Msg("Saved updated cookies")
	}
}

func (gc *GMClient) invalidateSession(ctx context.Context, state status.BridgeState, deletePairing, deleteCookies bool) {
	gc.cookieLock.Lock()
	sess := gc.Meta.Session
	if sess == nil {
		gc.cookieLock.Unlock()
		zerolog.Ctx(ctx).Debug().Msg("Session already cleared, not invalidating")
		return
	}
	if deletePairing && deleteCookies {
		gc.Meta.Session = nil
	} else if deletePairing {
		sess.ClearPairing()
	} else if deleteCookies {
		sess.SetCookies(nil)
	} else {
		panic(fmt.Errorf("invalid invalidateSession call with both deletePairing and deleteCookies set to false"))
	}
	err := gc.UserLogin.Save(ctx)
	gc.cookieLock.Unlock()
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save user login after invalidating session")
	}
	gc.Disconnect()
	if deletePairing {
		gc.Client = nil
	}
	gc.UserLogin.BridgeState.Send(state)
}

const pairedPhoneCheckInterval = 6 * time.Hour

func (gc *GMClient) checkPairedPhone() {
	cli, sess := gc.Client, gc.Meta.Session
	if gc.PhoneResponding.Load() || cli == nil || sess == nil || !sess.IsGoogleAccount() ||
		!gc.phoneCheckRunning.CompareAndSwap(false, true) {
		return
	}
	defer gc.phoneCheckRunning.Store(false)
	if time.Since(gc.Meta.PhoneCheckedAt.Time) < pairedPhoneCheckInterval {
		return
	}
	log := gc.UserLogin.Log.With().Str("action", "check paired phone").Logger()
	ctx := log.WithContext(gc.Main.br.BackgroundCtx)
	gc.Meta.PhoneCheckedAt = jsontime.UnixNow()
	if err := gc.UserLogin.Save(ctx); err != nil {
		log.Err(err).Msg("Failed to save paired phone check time")
	}
	checkCtx, cancel := context.WithTimeout(ctx, 1*time.Minute)
	registered, err := cli.PairedPhoneRegistered(checkCtx)
	cancel()
	if err != nil {
		log.Warn().Err(err).Msg("Failed to check if the paired phone is still registered")
	} else if registered {
		log.Debug().Msg("Paired phone is still registered on the Google account")
	} else if gc.Client != cli || gc.PhoneResponding.Load() {
		log.Debug().Msg("Paired phone is no longer registered, but the phone responded or the client was replaced")
	} else {
		log.Warn().Msg("Paired phone is no longer registered on the Google account")
		gc.invalidateSession(ctx, status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      GMPairedPhoneGone,
			UserAction: status.UserActionRelogin,
		}, true, false)
	}
}

func (gc *GMClient) hackyResetActive() {
	if gc.didHackySetActive {
		return
	}
	gc.didHackySetActive = true
	gc.noDataReceivedRecently = false
	gc.lastDataReceived = time.Time{}
	time.Sleep(7 * time.Second)
	if !gc.ready && gc.PhoneResponding.Load() && gc.Client != nil {
		gc.UserLogin.Log.Warn().Msg("Client is still not ready, trying to re-set active session")
		err := gc.Client.SetActiveSession(gc.UserLogin.Log.WithContext(context.TODO()))
		if err != nil {
			gc.UserLogin.Log.Err(err).Msg("Failed to re-set active session")
		}
		time.Sleep(7 * time.Second)
		if !gc.ready && gc.PhoneResponding.Load() && gc.Client != nil {
			gc.UserLogin.Log.Warn().Msg("Client is still not ready, reconnecting")
			gc.ResetClient()
			gc.Connect(gc.UserLogin.Log.WithContext(context.TODO()))
		}
	}
}

type ReactionSyncEvent struct {
	*gmproto.Message
	g *GMClient
}

var _ bridgev2.RemoteReactionSync = (*ReactionSyncEvent)(nil)

func (r *ReactionSyncEvent) GetType() bridgev2.RemoteEventType {
	return bridgev2.RemoteEventReactionSync
}

func (r *ReactionSyncEvent) GetPortalKey() networkid.PortalKey {
	return r.g.PortalKeyForConversation(context.TODO(), r.ConversationID)
}

func (r *ReactionSyncEvent) AddLogContext(c zerolog.Context) zerolog.Context {
	return c.
		Str("message_id", r.MessageID).
		Stringer("message_status", r.GetMessageStatus().GetStatus())
}

func (r *ReactionSyncEvent) GetSender() bridgev2.EventSender {
	return bridgev2.EventSender{}
}

func (r *ReactionSyncEvent) GetTargetMessage() networkid.MessageID {
	return r.g.MakeMessageID(r.MessageID)
}

func (r *ReactionSyncEvent) GetReactions() *bridgev2.ReactionSyncData {
	data := bridgev2.ReactionSyncData{
		Users:       make(map[networkid.UserID]*bridgev2.ReactionSyncUser),
		HasAllUsers: true,
	}
	var extraData map[string]any
	if time.Since(time.UnixMicro(r.Timestamp)) > 1*24*time.Hour {
		// Extremely hacky hack to prevent notifications for reactions to old messages
		extraData = map[string]any{
			"org.matrix.msc2716.historical": true,
		}
	}
	addReaction := func(participantID, emoji string) {
		userID := r.g.MakeUserID(participantID)
		reacts, ok := data.Users[userID]
		if !ok {
			reacts = &bridgev2.ReactionSyncUser{
				HasAllReactions: true,
			}
			data.Users[userID] = reacts
		}
		reacts.Reactions = append(reacts.Reactions, &bridgev2.BackfillReaction{
			Sender:       r.g.makeEventSender(context.TODO(), r.ConversationID, participantID, false, false),
			Emoji:        emoji,
			ExtraContent: extraData,
		})
	}
	for _, reaction := range r.Reactions {
		var emoji string
		switch reaction.GetData().GetType() {
		case gmproto.EmojiType_EMOTIFY:
			emoji = ":custom:"
		case gmproto.EmojiType_CUSTOM:
			emoji = reaction.GetData().GetUnicode()
		default:
			emoji = reaction.GetData().GetType().Unicode()
			if emoji == "" {
				continue
			}
		}
		for _, participant := range reaction.GetParticipantIDs() {
			addReaction(participant, emoji)
		}
	}
	return &data
}

type MessageUpdateEvent struct {
	*libgm.WrappedMessage
	g                *GMClient
	bundle           []*database.Message
	chatIDChanged    bool
	pendingFullMedia []fullMediaRequest
}

var (
	_ bridgev2.RemoteEdit                  = (*MessageUpdateEvent)(nil)
	_ bridgev2.RemoteEventWithBundledParts = (*MessageUpdateEvent)(nil)
	_ bridgev2.RemoteEventWithTimestamp    = (*MessageUpdateEvent)(nil)
	_ bridgev2.RemotePostHandlerWithResult = (*MessageUpdateEvent)(nil)
)

func (m *MessageUpdateEvent) GetType() bridgev2.RemoteEventType {
	return bridgev2.RemoteEventEdit
}

func (m *MessageUpdateEvent) GetPortalKey() networkid.PortalKey {
	return m.g.PortalKeyForConversation(context.TODO(), m.ConversationID)
}

func (m *MessageUpdateEvent) AddLogContext(c zerolog.Context) zerolog.Context {
	return c.
		Str("message_id", m.MessageID).
		Stringer("message_status", m.GetMessageStatus().GetStatus()).
		Time("message_ts", time.UnixMicro(m.Timestamp))
}

func (m *MessageUpdateEvent) GetSender() bridgev2.EventSender {
	return m.g.getEventSenderFromMessage(context.TODO(), m.Message)
}

func (m *MessageUpdateEvent) GetTargetMessage() networkid.MessageID {
	return m.g.MakeMessageID(m.MessageID)
}

func (m *MessageUpdateEvent) GetTargetDBMessage() []*database.Message {
	return m.bundle
}

func (m *MessageUpdateEvent) GetTimestamp() time.Time {
	if m.chatIDChanged {
		return time.UnixMicro(m.Timestamp)
	}
	return time.Time{}
}

const MaxDelayForNewMessagePart = 24 * time.Hour

func (m *MessageUpdateEvent) ConvertEdit(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message) (*bridgev2.ConvertedEdit, error) {
	var preserveExisting DBMessages
	if !m.chatIDChanged {
		preserveExisting = existing
	}
	converted := m.g.convertGoogleMessage(ctx, portal, intent, m.WrappedMessage, len(existing) == 1, preserveExisting, &m.pendingFullMedia)
	if converted == nil || len(converted.Parts) == 0 {
		if DBMessages(existing).HasPendingMedia() && hasUnsupportedRBMMedia(m.Message) {
			return &bridgev2.ConvertedEdit{
				DeletedParts: existing,
			}, nil
		}
		return nil, fmt.Errorf("%w: didn't get converted parts for updated event", bridgev2.ErrIgnoringRemoteEvent)
	}
	existingPartMap := make(map[networkid.PartID]*database.Message)
	for _, msg := range existing {
		existingPartMap[msg.PartID] = msg
	}
	modifiedParts := make([]*bridgev2.ConvertedEditPart, 0, len(converted.Parts))
	newParts := converted.Parts[:0]

	prevMainMeta := existing[0].Metadata.(*MessageMetadata)
	newMainMeta := converted.Parts[0].DBMetadata.(*MessageMetadata)
	newMainMeta.IsOutgoing = prevMainMeta.IsOutgoing
	newMainMeta.MSSSent = prevMainMeta.MSSSent
	newMainMeta.MSSFailSent = prevMainMeta.MSSFailSent
	newMainMeta.MSSDeliverySent = prevMainMeta.MSSDeliverySent
	newMainMeta.ReadReceiptSent = prevMainMeta.ReadReceiptSent

	for i := range m.pendingFullMedia {
		if existingPart := DBMessages(existing).findMediaPart(m.pendingFullMedia[i].ActionMessageID); existingPart != nil {
			oldMeta := existingPart.Metadata.(*MessageMetadata)
			if oldMeta.MediaID != "" && !oldMeta.MediaIsThumbnail && !oldMeta.MediaPending && !oldMeta.MediaFailed {
				m.pendingFullMedia[i].forceRetry = true
			}
		}
	}

	for _, part := range converted.Parts {
		if existingPart, ok := existingPartMap[part.ID]; ok {
			delete(existingPartMap, part.ID)
			oldMeta := existingPart.Metadata.(*MessageMetadata)
			newMeta := part.DBMetadata.(*MessageMetadata)
			if m.g.Main.directMedia {
				newMeta.inheritMediaIDs(oldMeta)
			}
			if (newMeta.MediaPending || newMeta.MediaFailed) && oldMeta.MediaID != "" && !oldMeta.MediaPending && !oldMeta.MediaFailed && (oldMeta.TextHash == "" || oldMeta.TextHash == newMeta.TextHash) {
				zerolog.Ctx(ctx).Debug().
					Str("part_id", string(part.ID)).
					Str("old_media_id", oldMeta.MediaID).
					Str("new_media_id", newMeta.MediaID).
					Msg("Not replacing already bridged media with unavailable update")
				if !newMeta.MediaFailed {
					newMeta.MediaID = oldMeta.MediaID
					if m.g.Main.directMedia {
						newMeta.MediaKey, newMeta.MediaMIME = oldMeta.MediaKey, oldMeta.MediaMIME
					}
				}
				newMeta.MediaIsThumbnail = oldMeta.MediaIsThumbnail
				newMeta.MediaPending = false
				newMeta.MediaFailed = false
				part.DontBridge = true
			}
			editPart := part.ToEditPart(existingPart)
			if editPart.TopLevelExtra == nil {
				editPart.TopLevelExtra = make(map[string]any)
			}
			editPart.TopLevelExtra["com.beeper.dont_render_edited"] = true
			modifiedParts = append(modifiedParts, editPart)
		} else if m.chatIDChanged || time.Since(time.UnixMicro(m.Timestamp)) < MaxDelayForNewMessagePart {
			newParts = append(newParts, part)
		} else {
			if len(m.pendingFullMedia) > 0 {
				partID := part.DBMetadata.(*MessageMetadata).MediaPartID
				m.pendingFullMedia = slices.DeleteFunc(m.pendingFullMedia, func(req fullMediaRequest) bool {
					return req.ActionMessageID == partID
				})
			}
			zerolog.Ctx(ctx).Warn().
				Any("existing_parts", maps.Keys(existingPartMap)).
				Str("part_id", string(part.ID)).
				Msg("Dropping message part in edit as old message doesn't have enough parts to edit")
		}
	}
	converted.Parts = newParts
	if len(newParts) == 0 {
		converted = nil
	}
	return &bridgev2.ConvertedEdit{
		ModifiedParts: modifiedParts,
		DeletedParts:  maps.Values(existingPartMap),
		AddedParts:    converted,
	}, nil
}

func (m *MessageUpdateEvent) PostHandleWithResult(ctx context.Context, portal *bridgev2.Portal, res bridgev2.EventHandlingResult) bridgev2.EventHandlingResult {
	if res.Success && !res.Ignored && len(m.pendingFullMedia) > 0 {
		m.g.startFullMediaRequests(m.pendingFullMedia)
	}
	return res
}

type MessageEvent struct {
	*libgm.WrappedMessage
	g                *GMClient
	pendingFullMedia []fullMediaRequest
}

var (
	_ bridgev2.RemoteMessage                  = (*MessageEvent)(nil)
	_ bridgev2.RemoteMessageWithTransactionID = (*MessageEvent)(nil)
	_ bridgev2.RemoteMessageUpsert            = (*MessageEvent)(nil)
	_ bridgev2.RemoteMessageRemove            = (*MessageEvent)(nil)
	_ bridgev2.RemoteEventThatMayCreatePortal = (*MessageEvent)(nil)
	_ bridgev2.RemoteEventWithTimestamp       = (*MessageEvent)(nil)
	_ bridgev2.RemoteEventWithStreamOrder     = (*MessageEvent)(nil)
	_ bridgev2.RemoteChatResyncBackfillBundle = (*MessageEvent)(nil)
	_ bridgev2.RemoteChatResyncWithInfo       = (*MessageEvent)(nil)
	_ bridgev2.RemotePostHandlerWithResult    = (*MessageEvent)(nil)
)

func (m *MessageEvent) GetType() bridgev2.RemoteEventType {
	switch m.GetMessageStatus().GetStatus() {
	case gmproto.MessageStatusType_MESSAGE_DELETED:
		return bridgev2.RemoteEventMessageRemove
	default:
		return bridgev2.RemoteEventMessageUpsert
	}
}

func (m *MessageEvent) GetPortalKey() networkid.PortalKey {
	return m.g.PortalKeyForConversation(context.TODO(), m.ConversationID)
}

func (m *MessageEvent) ShouldCreatePortal() bool {
	if conv, ok := m.g.chatInfoCache.Get(m.ConversationID); ok {
		switch conv.GetStatus() {
		case gmproto.ConversationStatus_SPAM_FOLDER, gmproto.ConversationStatus_DELETED, gmproto.ConversationStatus_TRASH_FOLDER:
			return false
		}
	}
	switch m.GetMessageStatus().GetStatus() {
	case gmproto.MessageStatusType_INCOMING_COMPLETE, gmproto.MessageStatusType_OUTGOING_COMPLETE,
		gmproto.MessageStatusType_OUTGOING_DELIVERED, gmproto.MessageStatusType_OUTGOING_DISPLAYED:
		m.g.UserLogin.Log.Warn().
			Str("message_id", m.MessageID).
			Str("conversation_id", m.ConversationID).
			Str("participant_id", m.ParticipantID).
			Str("status", m.GetMessageStatus().GetStatus().String()).
			Msg("Portal doesn't exist for normal message, allowing creation")
		return true
	default:
		return false
	}
}

func (m *MessageEvent) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	info, err := m.getChatInfo(ctx, portal)
	if err != nil {
		// bridgev2 still tries to create the room after an error, and room creation calls
		// GMClient.GetChatInfo, so hand it this error instead of asking the phone again.
		m.g.chatInfoErrors.Set(m.ConversationID, chatInfoError{err: err, at: time.Now()})
	}
	return info, err
}

func (m *MessageEvent) getChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	if failedAt, failed := m.g.chatInfoFetchFailed.Get(m.ConversationID); !failed || time.Since(failedAt) > chatInfoFetchCooldown {
		info, err := m.g.GetChatInfo(ctx, portal)
		if !errors.Is(err, libgm.ErrPhoneNotResponding) {
			return info, err
		}
		m.g.chatInfoFetchFailed.Set(m.ConversationID, time.Now())
	}
	phone := m.GetSomeKindOfGroupID().GetMaybePhoneNumber()
	if phone != "" {
		m.g.dmsLock.Lock()
		existingDM := m.g.dmsByPhone[normalizeIdentifier(&gmproto.SmallInfo{Number: phone})]
		m.g.dmsLock.Unlock()
		if existingDM != nil && existingDM.PortalID != portal.ID {
			return nil, fmt.Errorf("phone didn't return conversation info and %s already has a DM portal", existingDM.PortalID)
		}
	}
	zerolog.Ctx(ctx).Warn().Msg("Phone didn't return conversation info, creating portal with only message info")
	info := &bridgev2.ChatInfo{
		Members: &bridgev2.ChatMemberList{
			MemberMap: map[networkid.UserID]bridgev2.ChatMember{
				"": {EventSender: bridgev2.EventSender{IsFromMe: true}},
			},
		},
		CanBackfill: true,
	}
	sender := m.GetSender()
	if phone != "" && !sender.IsFromMe {
		ghost, err := m.g.Main.br.GetGhostByID(ctx, sender.Sender)
		if err != nil {
			return nil, err
		}
		info.Type = ptr.Ptr(database.RoomTypeDM)
		info.Name = bridgev2.DefaultChatName
		info.Members.IsFull = true
		info.Members.MemberMap[sender.Sender] = bridgev2.ChatMember{
			EventSender: sender,
			UserInfo:    m.g.wrapParticipantInfo(ctx, ghost, m.GetSenderParticipant(), &participantThumbnails{}),
		}
	}
	return info, nil
}

// Flag incoming messages younger than this as latest such that we skip them during the backfill
// stage and they come through as a regular incoming message.
const backfillLatestMaxAge = 1 * time.Hour

func (m *MessageEvent) GetBundledBackfillData() any {
	if time.Since(m.GetTimestamp()) > backfillLatestMaxAge {
		return nil
	}
	return &backfillBundleData{LatestMessageID: m.MessageID}
}

// Needed for GetBundledBackfillData to run
func (m *MessageEvent) CheckNeedsBackfill(ctx context.Context, latestMessage *database.Message) (bool, error) {
	return false, nil
}

func (m *MessageEvent) AddLogContext(c zerolog.Context) zerolog.Context {
	return c.
		Stringer("message_status", m.GetMessageStatus().GetStatus()).
		Time("message_ts", m.GetTimestamp()).
		Str("participant_id", m.ParticipantID)
}

func (m *MessageEvent) GetSender() bridgev2.EventSender {
	return m.g.getEventSenderFromMessage(context.TODO(), m.Message)
}

func (gc *GMClient) getEventSenderFromMessage(ctx context.Context, m *gmproto.Message) bridgev2.EventSender {
	status := m.GetMessageStatus().GetStatus()
	// Tombstone events should be sent by the bot
	if status >= 200 && status < 300 {
		return bridgev2.EventSender{}
	} else if status == gmproto.MessageStatusType_MESSAGE_DELETED && m.ParticipantID == "" {
		return bridgev2.EventSender{}
	}
	// Statuses between 1 and 99 are outgoing types, 100-199 are incoming
	forceOutgoing := status >= 1 && status < 100
	forceIncoming := status >= 100 && status < 200
	return gc.makeEventSender(ctx, m.ConversationID, m.ParticipantID, forceOutgoing, forceIncoming)
}

func findAlternateParticipantID(chatInfo *gmproto.Conversation, participantID string) string {
	var matchedParticipant *gmproto.Participant
	for _, participant := range chatInfo.GetParticipants() {
		if !participant.IsVisible && participant.GetID().GetParticipantID() == participantID && participant.GetID().GetNumber() != "" {
			matchedParticipant = participant
		}
	}
	if matchedParticipant == nil {
		return participantID
	}
	for _, participant := range chatInfo.GetParticipants() {
		if participant.IsVisible && participant.GetID().GetNumber() == matchedParticipant.GetID().GetNumber() {
			return participant.GetID().GetParticipantID()
		}
	}
	return participantID
}

func getPhoneNumberParticipantID(chatInfo *gmproto.Conversation, phoneNumber string) string {
	if chatInfo == nil || phoneNumber == "" {
		return ""
	}
	var invisible *gmproto.Participant
	for _, participant := range chatInfo.GetParticipants() {
		if participant.GetID().GetNumber() == phoneNumber {
			if participant.IsVisible {
				return participant.GetID().GetParticipantID()
			}
			invisible = participant
		}
	}
	if invisible != nil {
		return invisible.GetID().GetParticipantID()
	}
	return ""
}

const chatInfoFetchCooldown = 5 * time.Minute

type contextKey int

const (
	contextKeyNoFetch contextKey = iota
)

// getChatInfoWithFetch returns cached conversation info, fetching it from the phone on a
// cache miss (e.g. after a bridge restart). Resolving alternate participant IDs requires
// the participant list, and using unresolved IDs creates ghosts that don't match the
// synced member list, causing membership churn in group chats.
func (gc *GMClient) getChatInfoWithFetch(ctx context.Context, conversationID string) *gmproto.Conversation {
	chatInfo, ok := gc.chatInfoCache.Get(conversationID)
	if ok {
		return chatInfo
	}
	if ctx.Value(contextKeyNoFetch) != nil || !gc.PhoneResponding.Load() {
		return nil
	}
	cli := gc.Client
	if cli == nil {
		return nil
	}
	if failedAt, failed := gc.chatInfoFetchFailed.Get(conversationID); failed && time.Since(failedAt) < chatInfoFetchCooldown {
		return nil
	}
	log := gc.UserLogin.Log.With().
		Str("action", "fetch chat info for participant resolution").
		Str("conversation_id", conversationID).
		Logger()
	conv, err := cli.GetConversation(log.WithContext(ctx), conversationID)
	if err != nil || conv == nil {
		gc.chatInfoFetchFailed.Set(conversationID, time.Now())
		log.Warn().AnErr("fetch_error", err).Msg("Failed to fetch conversation info on cache miss")
		return nil
	}
	gc.chatInfoFetchFailed.Delete(conversationID)
	gc.chatInfoCache.Set(conversationID, conv)
	go gc.syncConversation(context.WithoutCancel(ctx), conv, "fetch")
	return conv
}

func (gc *GMClient) makeEventSender(ctx context.Context, conversationID, participantID string, forceOutgoing, forceIncoming bool) bridgev2.EventSender {
	isFromMe := !forceIncoming && (forceOutgoing || participantID == "1" || gc.Meta.IsSelfParticipantID(participantID))
	if !isFromMe && conversationID != "" {
		chatInfo := gc.getChatInfoWithFetch(ctx, conversationID)
		if chatInfo != nil {
			participantID = findAlternateParticipantID(chatInfo, participantID)
		}
	}
	return bridgev2.EventSender{
		IsFromMe:    isFromMe,
		Sender:      gc.MakeUserID(participantID),
		ForceDMUser: !isFromMe,
	}
}

func (m *MessageEvent) GetID() networkid.MessageID {
	return m.g.MakeMessageID(m.MessageID)
}

func (m *MessageEvent) GetTransactionID() networkid.TransactionID {
	return networkid.TransactionID(m.TmpID)
}

func (m *MessageEvent) GetTargetMessage() networkid.MessageID {
	return m.GetID()
}

func (m *MessageEvent) GetTimestamp() time.Time {
	return time.UnixMicro(m.Timestamp)
}

func (m *MessageEvent) GetStreamOrder() int64 {
	// The phone's local clock is the source of truth, so it should be fine for stream orders
	return m.Timestamp
}

func getTextPart(msg *gmproto.Message) (*bridgev2.ConvertedMessagePart, string) {
	content := &event.MessageEventContent{
		MsgType: event.MsgText,
	}
	textHasher := sha256.New()
	textHasher.Write([]byte(msg.GetSubject()))
	textHasher.Write([]byte{0x00})
	if msg.GetSubject() != "" {
		content.Format = event.FormatHTML
		content.Body = fmt.Sprintf("\n**%s**", msg.GetSubject())
		content.FormattedBody = fmt.Sprintf("<strong>%s</strong>", event.TextToHTML(msg.GetSubject()))
	}
	for _, part := range msg.GetMessageInfo() {
		var text string
		switch data := part.Data.(type) {
		case *gmproto.MessageInfo_MessageContent:
			text = data.MessageContent.GetContent()
		case *gmproto.MessageInfo_LocationContent:
			text = data.LocationContent.GetMessageContent().GetContent()
		default:
			continue
		}
		textHasher.Write([]byte(text))
		textHasher.Write([]byte{0x00})
		content.Body = fmt.Sprintf("%s\n%s", content.Body, text)
		if content.Format == event.FormatHTML {
			content.FormattedBody += fmt.Sprintf("<br>%s", event.TextToHTML(text))
		}
	}
	content.Body = strings.TrimPrefix(content.Body, "\n")
	if hasLinkPreview(msg) {
		preview := msg.GetLinkPreview()
		content.BeeperLinkPreviews = []*event.BeeperLinkPreview{{
			MatchedURL: preview.GetURL(),
			LinkPreview: event.LinkPreview{
				Title:       preview.GetTitle(),
				Description: preview.GetDescription(),
			},
		}}
	}
	var textHash string
	if len(content.Body) > 0 {
		textHash = hex.EncodeToString(textHasher.Sum(nil))
	}
	downloadStatus := downloadPendingStatusMessage(msg.GetMessageStatus().GetStatus())
	if len(downloadStatus) > 0 {
		if len(content.Body) > 0 {
			content.EnsureHasHTML()
			content.Body = fmt.Sprintf("%s\n\n%s", content.Body, downloadStatus)
			content.FormattedBody = fmt.Sprintf("<p>%s</p><p>%s</p>", content.FormattedBody, event.TextToHTML(downloadStatus))
		} else {
			content.Body = downloadStatus
		}
	}
	if len(content.Body) == 0 {
		return nil, textHash
	}
	return &bridgev2.ConvertedMessagePart{
		ID:      "",
		Type:    event.EventMessage,
		Content: content,
		Extra:   nil,
		DBMetadata: &MessageMetadata{
			Type:              msg.GetMessageStatus().GetStatus(),
			MessageType:       msg.GetType(),
			TextHash:          textHash,
			HasLinkPreview:    content.BeeperLinkPreviews != nil,
			GlobalMediaStatus: downloadStatus,
			GlobalPartCount:   len(msg.MessageInfo),
		},
	}, textHash
}

func isUnsupportedRBMMedia(media *gmproto.MediaContent) bool {
	if media == nil || media.GetMediaID() != "" || media.GetThumbnailMediaID() != "" {
		return false
	}
	switch media.GetMimeType() {
	case "application/vnd.gsma.botmessage.v1.0+json",
		"application/vnd.gsma.botsuggestion.response.v1.0+json":
		return true
	default:
		return false
	}
}

func hasUnsupportedRBMMedia(msg *gmproto.Message) bool {
	for _, part := range msg.GetMessageInfo() {
		if media, ok := part.GetData().(*gmproto.MessageInfo_MediaContent); ok && isUnsupportedRBMMedia(media.MediaContent) {
			return true
		}
	}
	return false
}

func hasLinkPreview(msg *gmproto.Message) bool {
	preview := msg.GetLinkPreview()
	return preview.GetURL() != "" && (preview.GetTitle() != "" || preview.GetDescription() != "")
}

func (gc *GMClient) addLinkPreviewImage(ctx context.Context, msg *gmproto.Message, preview *event.BeeperLinkPreview) {
	if msg.GetLinkPreview().GetImageURL() == "" {
		return
	}
	conn, ok := gc.Main.br.Matrix.(bridgev2.MatrixConnectorWithURLPreviews)
	if !ok {
		return
	}
	mxPreview, err := conn.GetURLPreview(mautrix.WithMaxRetries(ctx, 0), preview.MatchedURL)
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Msg("Failed to get link preview image from homeserver")
		return
	}
	preview.ImageURL = mxPreview.ImageURL
	preview.ImageSize = mxPreview.ImageSize
	preview.ImageWidth = mxPreview.ImageWidth
	preview.ImageHeight = mxPreview.ImageHeight
	preview.ImageType = mxPreview.ImageType
}

func shouldIgnoreStatus(status gmproto.MessageStatusType, isDM bool) bool {
	switch status {
	case gmproto.MessageStatusType_TOMBSTONE_PROTOCOL_SWITCH_TO_TEXT,
		gmproto.MessageStatusType_TOMBSTONE_PROTOCOL_SWITCH_TO_RCS,
		gmproto.MessageStatusType_TOMBSTONE_PROTOCOL_SWITCH_TO_ENCRYPTED_RCS,
		gmproto.MessageStatusType_TOMBSTONE_PROTOCOL_SWITCH_TO_ENCRYPTED_RCS_INFO,
		gmproto.MessageStatusType_TOMBSTONE_ONE_ON_ONE_SMS_CREATED,
		gmproto.MessageStatusType_TOMBSTONE_ONE_ON_ONE_RCS_CREATED,
		gmproto.MessageStatusType_TOMBSTONE_ENCRYPTED_ONE_ON_ONE_RCS_CREATED,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_TEXT_TO_E2EE,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_E2EE_TO_TEXT,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_RCS_TO_E2EE,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_E2EE_TO_RCS:
		return isDM
	case gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_ENCRYPTED_GROUP_CREATED,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_GROUP_PROTOCOL_SWITCH_E2EE_TO_RCS,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_GROUP_PROTOCOL_SWITCH_RCS_TO_E2EE,
		gmproto.MessageStatusType_TOMBSTONE_RCS_GROUP_CREATED,
		gmproto.MessageStatusType_TOMBSTONE_MMS_GROUP_CREATED,
		gmproto.MessageStatusType_TOMBSTONE_SMS_BROADCAST_CREATED,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PARTICIPANT_THEME_CHANGE,
		gmproto.MessageStatusType_TOMBSTONE_SHOW_LINK_PREVIEWS,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_ACTIVE_SELF_IDENTITY_CHANGED:
		return true
	default:
		return false
	}
}

func downloadStatusRank(status gmproto.MessageStatusType) int {
	switch status {
	case gmproto.MessageStatusType_INCOMING_AUTO_DOWNLOADING:
		return 0
	case gmproto.MessageStatusType_INCOMING_MANUAL_DOWNLOADING,
		gmproto.MessageStatusType_INCOMING_RETRYING_AUTO_DOWNLOAD,
		gmproto.MessageStatusType_INCOMING_DOWNLOAD_FAILED,
		gmproto.MessageStatusType_INCOMING_YET_TO_MANUAL_DOWNLOAD,
		gmproto.MessageStatusType_INCOMING_RETRYING_MANUAL_DOWNLOAD,
		gmproto.MessageStatusType_INCOMING_DOWNLOAD_FAILED_SIM_HAS_NO_DATA,
		gmproto.MessageStatusType_INCOMING_DOWNLOAD_FAILED_TOO_LARGE,
		gmproto.MessageStatusType_INCOMING_DOWNLOAD_CANCELED:
		return 1
	default:
		return 100
	}
}

func downloadPendingStatusMessage(status gmproto.MessageStatusType) string {
	switch status {
	case gmproto.MessageStatusType_INCOMING_YET_TO_MANUAL_DOWNLOAD:
		return "Attachment message (auto-download is disabled, use Messages on Android to download)"
	case gmproto.MessageStatusType_INCOMING_MANUAL_DOWNLOADING,
		gmproto.MessageStatusType_INCOMING_AUTO_DOWNLOADING,
		gmproto.MessageStatusType_INCOMING_RETRYING_MANUAL_DOWNLOAD,
		gmproto.MessageStatusType_INCOMING_RETRYING_AUTO_DOWNLOAD:
		return "Downloading message..."
	case gmproto.MessageStatusType_INCOMING_DOWNLOAD_FAILED:
		return "Message download failed"
	case gmproto.MessageStatusType_INCOMING_DOWNLOAD_FAILED_TOO_LARGE:
		return "Message download failed (too large)"
	case gmproto.MessageStatusType_INCOMING_DOWNLOAD_FAILED_SIM_HAS_NO_DATA:
		return "Message download failed (no mobile data connection)"
	case gmproto.MessageStatusType_INCOMING_DOWNLOAD_CANCELED:
		return "Message download canceled"
	default:
		return ""
	}
}

func idToInt(id networkid.MessageID) int {
	_, idPart := parseAnyID(string(id))
	i, err := strconv.Atoi(idPart)
	if err != nil {
		return 0
	}
	return i
}

type DBMessages []*database.Message

func (dbm DBMessages) GetMainMeta() *MessageMetadata {
	return dbm[0].Metadata.(*MessageMetadata)
}

func (dbm DBMessages) HasPendingMedia() bool {
	for _, msg := range dbm {
		if msg.Metadata.(*MessageMetadata).MediaPending {
			return true
		}
	}
	return false
}

func (dbm DBMessages) findMediaPart(actionMessageID string) *database.Message {
	for _, part := range dbm {
		if part.Metadata.(*MessageMetadata).MediaPartID == actionMessageID {
			return part
		}
	}
	return nil
}

func (dbm DBMessages) MessageWasEdited(new *gmproto.Message) (edited bool, changes *zerolog.Event) {
	changes = zerolog.Dict()
	for _, part := range new.GetMessageInfo() {
		if dbm.GetMainMeta().IsOutgoing {
			break
		}
		data, ok := part.Data.(*gmproto.MessageInfo_MediaContent)
		if !ok || isUnsupportedRBMMedia(data.MediaContent) {
			continue
		}
		subDict := zerolog.Dict()
		fullMediaID := data.MediaContent.GetMediaID()
		bestMediaID := cmp.Or(fullMediaID, data.MediaContent.GetThumbnailMediaID())
		subDict.Str("new_media_id", bestMediaID)
		existingPart := dbm.findMediaPart(part.GetActionMessageID())
		var didChange bool
		if existingPart == nil {
			subDict.Str("old_entry_type", "not found")
			didChange = true
		} else {
			if existingPart.PartID == "" {
				subDict.Str("old_entry_type", "merged")
			} else {
				subDict.Str("old_entry_type", "exact")
			}
			existingPartMeta := existingPart.Metadata.(*MessageMetadata)
			subDict.Str("old_media_id", existingPartMeta.MediaID)
			if fullMediaID == "" && existingPartMeta.MediaID != "" && !existingPartMeta.MediaPending && !existingPartMeta.MediaFailed {
				didChange = false
			} else if fullMediaID != "" && existingPartMeta.MediaIsThumbnail && existingPartMeta.MediaID != fullMediaID {
				didChange = true
			} else {
				didChange = existingPartMeta.MediaID != bestMediaID && !slices.Contains(existingPartMeta.MediaIDs, bestMediaID)
			}
			subDict.Bool("did_change", didChange)
		}
		changes.Dict(part.GetActionMessageID(), subDict)
		edited = edited || didChange
	}
	_, newTextHash := getTextPart(new)
	oldTextHash := dbm.GetMainMeta().TextHash
	if oldTextHash != newTextHash {
		edited = true
		changes.
			Str("old_text_hash", oldTextHash).
			Str("new_text_hash", newTextHash)
	}
	if mainMeta := dbm.GetMainMeta(); !mainMeta.IsOutgoing && !mainMeta.HasLinkPreview && newTextHash != "" && hasLinkPreview(new) {
		edited = true
		changes.Bool("added_link_preview", true)
	}
	return
}

func (m *MessageEvent) hasInProgressMedia() bool {
	for _, part := range m.MessageInfo {
		media, ok := part.GetData().(*gmproto.MessageInfo_MediaContent)
		if ok && !isUnsupportedRBMMedia(media.MediaContent) && media.MediaContent.GetMediaID() == "" && media.MediaContent.GetThumbnailMediaID() == "" {
			return true
		}
	}
	return false
}

const DeleteAndResendThreshold = 7 * 24 * time.Hour

func (m *MessageEvent) HandleExisting(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message) (bridgev2.UpsertResult, error) {
	var result bridgev2.UpsertResult
	log := *zerolog.Ctx(ctx)
	dbm := DBMessages(existing)
	existingMeta := dbm.GetMainMeta()
	newStatus := m.GetMessageStatus().GetStatus()
	// Messages in different portals may have race conditions, ignore the most common case
	// (group MMS event happens in DM after group).
	if downloadStatusRank(newStatus) < downloadStatusRank(existingMeta.Type) {
		log.Debug().
			Stringer("old_status", existingMeta.Type).
			Stringer("new_status", newStatus).
			Msg("Ignoring message status change as it's a downgrade")
		return result, nil
	}
	if m.GetTimestamp().Sub(existing[0].Timestamp) > DeleteAndResendThreshold {
		err := m.g.Main.br.DB.Message.DeleteAllParts(ctx, portal.Receiver, existing[0].ID)
		log.Warn().
			AnErr("delete_error", err).
			Time("orig_timestamp", existing[0].Timestamp).
			Time("new_timestamp", m.GetTimestamp()).
			Msg("Got message update with very different timestamp, sending it as a new message")
		result.ContinueMessageHandling = true
		return result, nil
	}
	reactionSyncEvt := &ReactionSyncEvent{Message: m.Message, g: m.g}
	result.SubEvents = []bridgev2.RemoteEvent{reactionSyncEvt}
	chatIDChanged := dbm[0].Room.ID != portal.ID
	hasPendingMedia := dbm.HasPendingMedia()
	updatedMediaIsComplete := !m.hasInProgressMedia()
	result.SaveParts = m.adoptRefreshedMedia(dbm)
	messageWasEdited, changes := dbm.MessageWasEdited(m.Message)
	doMessageResync := chatIDChanged ||
		existingMeta.GlobalMediaStatus != downloadPendingStatusMessage(newStatus) ||
		(hasPendingMedia && updatedMediaIsComplete) ||
		messageWasEdited ||
		existingMeta.GlobalPartCount != len(m.MessageInfo)
	needsMSSEvent := (existingMeta.IsOutgoing || existingMeta.MSSFailSent) && !existingMeta.MSSSent && isSuccessfullySentStatus(newStatus)
	needsMSSFailureEvent := !existingMeta.MSSFailSent && !existingMeta.MSSSent && getFailMessage(newStatus) != ""
	needsMSSDeliveryEvent := !existingMeta.MSSDeliverySent && portal.RoomType == database.RoomTypeDM && (newStatus == gmproto.MessageStatusType_OUTGOING_DELIVERED || newStatus == gmproto.MessageStatusType_OUTGOING_DISPLAYED)
	needsReadReceipt := !existingMeta.ReadReceiptSent && portal.RoomType == database.RoomTypeDM && newStatus == gmproto.MessageStatusType_OUTGOING_DISPLAYED
	needsGroupReadReceipt := portal.RoomType != database.RoomTypeDM &&
		newStatus == gmproto.MessageStatusType_OUTGOING_DISPLAYED &&
		m.GetMessageStatus().GetStatusText() != existingMeta.GlobalStatusText &&
		strings.HasPrefix(m.GetMessageStatus().GetStatusText(), "Read by ")
	needsSomeMSSEvent := needsMSSEvent || needsMSSFailureEvent || needsMSSDeliveryEvent || needsReadReceipt
	if existingMeta.Type == newStatus && !doMessageResync && !needsSomeMSSEvent {
		logEvt := log.Debug().
			Stringer("old_status", existingMeta.Type).
			Bool("has_pending_media", hasPendingMedia).
			Bool("updated_media_is_complete", updatedMediaIsComplete).
			Dict("message_change_debug_data", changes)
		if hasPendingMedia {
			debugData := zerolog.Dict()
			for _, part := range m.MessageInfo {
				media, ok := part.GetData().(*gmproto.MessageInfo_MediaContent)
				if ok {
					debugData.Dict(
						part.GetActionMessageID(),
						zerolog.Dict().
							Str("media_id", media.MediaContent.GetMediaID()).
							Str("thumbnail_media_id", media.MediaContent.GetThumbnailMediaID()).
							Int64("size", media.MediaContent.GetSize()).
							Int64("width", media.MediaContent.GetDimensions().GetWidth()).
							Int64("height", media.MediaContent.GetDimensions().GetHeight()).
							Bool("has_key", len(media.MediaContent.GetDecryptionKey()) > 0).
							Bool("has_thumbnail_key", len(media.MediaContent.GetThumbnailDecryptionKey()) > 0).
							Bool("has_unknown_fields", len(media.MediaContent.ProtoReflect().GetUnknown()) > 0),
					)
				} else {
					debugData.Str(part.GetActionMessageID(), "not media")
				}
			}
			logEvt = logEvt.Dict("pending_media_debug_data", debugData)
		}
		logEvt.Msg("Nothing changed in message update, just syncing reactions")
		if isCompletedMessageStatus(newStatus) && time.Since(m.GetTimestamp()) < pendingMediaMaxAge {
			if hasPendingMedia {
				for _, part := range m.MessageInfo {
					media, ok := part.GetData().(*gmproto.MessageInfo_MediaContent)
					if ok && media.MediaContent.GetMediaID() == "" && media.MediaContent.GetThumbnailMediaID() == "" {
						m.g.schedulePendingMediaRequest(m.MessageID, part.GetActionMessageID())
					}
				}
			}
			m.queueThumbnailMediaRetries(dbm)
		}
		return result, nil
	}
	log.Debug().
		Str("old_status", existingMeta.Type.String()).
		Bool("has_pending_media", hasPendingMedia).
		Bool("updated_media_is_complete", updatedMediaIsComplete).
		Int("old_part_count", existingMeta.GlobalPartCount).
		Int("new_part_count", len(m.MessageInfo)).
		Dict("message_change_debug_data", changes).
		Bool("do_message_resync", doMessageResync).
		Bool("needs_some_mss_event", needsSomeMSSEvent).
		Msg("Message status changed")
	if chatIDChanged {
		log = log.With().Str("old_chat_id", string(dbm[0].Room.ID)).Logger()
		if downloadPendingStatusMessage(newStatus) != "" && portal.RoomType != database.RoomTypeDM {
			log.Debug().
				Dict("message_change_debug_data", changes).
				Msg("Ignoring chat ID change from group chat as update is a pending download")
			return bridgev2.UpsertResult{}, nil
		}
		ctx = log.WithContext(ctx)
		oldPortal, err := portal.Bridge.GetPortalByKey(ctx, dbm[0].Room)
		if err != nil {
			log.Err(err).Msg("Failed to get old portal to remove messages")
		} else if oldPortal == nil || oldPortal.MXID == "" {
			log.Warn().Msg("Old portal doesn't have a room")
		} else {
			log.Debug().
				Str("sender_id", string(dbm[0].SenderID)).
				Msg("Redacting events from old room")
			//lint:ignore SA1019 -
			oldPortal.Internal().RedactMessageParts(ctx, dbm, intent, time.Time{}, "", true)
		}
	}
	if doMessageResync {
		editEvt := &MessageUpdateEvent{
			WrappedMessage: m.WrappedMessage,
			g:              m.g,
			bundle:         dbm,
			chatIDChanged:  chatIDChanged,
		}
		result.SubEvents = []bridgev2.RemoteEvent{editEvt, reactionSyncEvt}
	} else if isCompletedMessageStatus(newStatus) && time.Since(m.GetTimestamp()) < pendingMediaMaxAge {
		m.queueThumbnailMediaRetries(dbm)
	}

	if needsMSSEvent {
		existingMeta.MSSSent = true
		var deliveredTo []id.UserID
		if portal.RoomType == database.RoomTypeDM && portal.Metadata.(*PortalMetadata).Type == gmproto.ConversationType_RCS {
			deliveredTo = []id.UserID{}
		}
		portal.Bridge.Matrix.SendMessageStatus(ctx, &bridgev2.MessageStatus{
			Status:      event.MessageStatusSuccess,
			DeliveredTo: deliveredTo,
		}, &bridgev2.MessageStatusEventInfo{
			RoomID:        portal.MXID,
			SourceEventID: dbm[0].Metadata.(*MessageMetadata).GetOrigMXID(dbm[0].MXID),
			NewEventID:    dbm[0].MXID,
			Sender:        dbm[0].SenderMXID,
			StreamOrder:   m.GetStreamOrder(),
		})
	} else if needsMSSFailureEvent {
		existingMeta.MSSFailSent = true
		msgStatus := wrapStatusInError(newStatus).(bridgev2.MessageStatus)
		if newStatus == gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC {
			if failMessage := m.g.getGenericFailMessage(m.Message); failMessage != "" {
				msgStatus = msgStatus.WithMessage(failMessage)
			}
		}
		portal.Bridge.Matrix.SendMessageStatus(ctx, &msgStatus, &bridgev2.MessageStatusEventInfo{
			RoomID:        portal.MXID,
			SourceEventID: dbm[0].Metadata.(*MessageMetadata).GetOrigMXID(dbm[0].MXID),
			NewEventID:    dbm[0].MXID,
			Sender:        dbm[0].SenderMXID,
			StreamOrder:   m.GetStreamOrder(),
		})
	}
	if needsMSSDeliveryEvent {
		existingMeta.MSSDeliverySent = true
		result.SubEvents = append(result.SubEvents, &simplevent.Receipt{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventDeliveryReceipt,
				PortalKey: portal.PortalKey,
				Sender:    bridgev2.EventSender{Sender: portal.OtherUserID},
			},
			Targets: []networkid.MessageID{dbm[0].ID},
		})
	}
	if needsReadReceipt {
		existingMeta.ReadReceiptSent = true
		result.SubEvents = append(result.SubEvents, &simplevent.Receipt{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventReadReceipt,
				PortalKey: portal.PortalKey,
				Sender:    bridgev2.EventSender{Sender: portal.OtherUserID},
			},
			LastTarget: dbm[0].ID,
		})
	} else if cachedMeta, ok := m.g.chatInfoCache.Get(m.ConversationID); needsGroupReadReceipt && ok {
		names := getNamesFromChatInfo(cachedMeta)
		existingMeta.GlobalStatusText = m.GetMessageStatus().GetStatusText()
		var newReadBy []string
		for readName := range strings.SplitSeq(strings.TrimPrefix(existingMeta.GlobalStatusText, "Read by "), ", ") {
			readName = strings.TrimSpace(readName)
			participantID := names[readName].Pop()
			if len(participantID) > 0 {
				newReadBy = append(newReadBy, participantID)
			}
		}
		addedReads, _ := exslices.Diff(newReadBy, existingMeta.GroupReadBy)
		existingMeta.GroupReadBy = newReadBy
		for _, participantID := range addedReads {
			result.SubEvents = append(result.SubEvents, &simplevent.Receipt{
				EventMeta: simplevent.EventMeta{
					Type:      bridgev2.RemoteEventReadReceipt,
					PortalKey: portal.PortalKey,
					Sender:    m.g.makeEventSender(context.TODO(), m.ConversationID, participantID, false, false),
				},
				LastTarget: dbm[0].ID,
			})
		}

	}
	result.SaveParts = true
	return result, nil
}

type nameList struct {
	visible   []string
	invisible []string
}

func (nl *nameList) Add(id string, visible bool) {
	if visible {
		nl.visible = append(nl.visible, id)
	} else {
		nl.invisible = append(nl.invisible, id)
	}
}

func (nl *nameList) Pop() (name string) {
	if nl == nil {
		return
	}
	if len(nl.visible) > 0 {
		name = nl.visible[0]
		nl.visible = nl.visible[1:]
	} else if len(nl.invisible) > 0 {
		name = nl.invisible[0]
		nl.invisible = nl.invisible[1:]
	}
	return
}

func getNamesFromChatInfo(chatInfo *gmproto.Conversation) map[string]*nameList {
	out := make(map[string]*nameList)
	for _, participant := range chatInfo.GetParticipants() {
		name := participant.FirstName
		if name == "" {
			name = participant.FormattedNumber
		}
		if participant.IsMe || name == "" || participant.GetID().GetParticipantID() == "" {
			continue
		}
		nl, ok := out[name]
		if !ok {
			nl = &nameList{}
			out[name] = nl
		}
		nl.Add(participant.ID.ParticipantID, participant.IsVisible)
	}
	return out
}

func (m *MessageEvent) ConvertMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI) (*bridgev2.ConvertedMessage, error) {
	log := zerolog.Ctx(ctx)
	portalMeta := portal.Metadata.(*PortalMetadata)
	rcsStatusChanged := false
	switch m.GetMessageStatus().GetStatus() {
	case gmproto.MessageStatusType_INCOMING_AUTO_DOWNLOADING, gmproto.MessageStatusType_INCOMING_RETRYING_AUTO_DOWNLOAD:
		return nil, fmt.Errorf("%w: not handling incoming auto-downloading MMS", bridgev2.ErrIgnoringRemoteEvent)
	case gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_RCS_TO_E2EE, gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_TEXT_TO_E2EE:
		if !portalMeta.ForceRCS {
			portalMeta.ForceRCS = true
			rcsStatusChanged = true
		}
	case gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_E2EE_TO_RCS, gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_E2EE_TO_TEXT:
		if portalMeta.ForceRCS {
			portalMeta.ForceRCS = false
			rcsStatusChanged = true
		}
	}
	if rcsStatusChanged {
		err := portal.Save(ctx)
		if err != nil {
			log.Warn().Err(err).Bool("force_rcs", portalMeta.ForceRCS).Msg("Failed to update portal to set force RCS flag")
		} else {
			log.Debug().Bool("force_rcs", portalMeta.ForceRCS).Msg("Changed portal force RCS flag")
		}
	}
	if time.Since(m.GetTimestamp()) > 24*time.Hour {
		lastMessage, err := portal.Bridge.DB.Message.GetLastPartAtOrBeforeTime(ctx, portal.PortalKey, time.Now().Add(10*time.Second))
		if err != nil {
			log.Warn().Err(err).Msg("Failed to get last message to check if received old message is too old")
		} else if lastMessage != nil && lastMessage.Timestamp.After(m.GetTimestamp()) {
			if idToInt(m.GetID()) > idToInt(lastMessage.ID) {
				log.Warn().
					Str("last_message_id", string(lastMessage.ID)).
					Time("last_message_ts", lastMessage.Timestamp).
					Msg("Not handling old message even though it has higher ID than last new one")
			} else {
				log.Debug().
					Str("last_message_id", string(lastMessage.ID)).
					Time("last_message_ts", lastMessage.Timestamp).
					Msg("Not handling old message")
			}
			return nil, fmt.Errorf("%w: not handling old message", bridgev2.ErrIgnoringRemoteEvent)
		}
	}
	return m.g.convertGoogleMessage(ctx, portal, intent, m.WrappedMessage, true, nil, &m.pendingFullMedia), nil
}

func (m *MessageEvent) PostHandleWithResult(ctx context.Context, portal *bridgev2.Portal, res bridgev2.EventHandlingResult) bridgev2.EventHandlingResult {
	if res.Success && !res.Ignored && len(m.pendingFullMedia) > 0 {
		m.g.startFullMediaRequests(m.pendingFullMedia)
	}
	return res
}

func (m *MessageMetadata) isThumbnailRow(thumbnailMediaID string) bool {
	return m.MediaIsThumbnail || (thumbnailMediaID != "" && m.MediaID == thumbnailMediaID && len(m.MediaKey) == 0 && len(m.MediaIDs) == 0)
}

func (m *MessageEvent) queueThumbnailMediaRetries(dbm DBMessages) {
	for _, part := range m.MessageInfo {
		media, ok := part.GetData().(*gmproto.MessageInfo_MediaContent)
		if !ok || isUnsupportedRBMMedia(media.MediaContent) || media.MediaContent.GetMediaID() != "" || media.MediaContent.GetThumbnailMediaID() == "" {
			continue
		}
		existingPart := dbm.findMediaPart(part.GetActionMessageID())
		if existingPart == nil {
			continue
		}
		existingMeta := existingPart.Metadata.(*MessageMetadata)
		thumbID := media.MediaContent.GetThumbnailMediaID()
		if existingMeta.isThumbnailRow(thumbID) && !existingMeta.MediaPending && !existingMeta.MediaFailed {
			m.pendingFullMedia = append(m.pendingFullMedia, fullMediaRequest{
				fullMediaRequestKey: fullMediaRequestKey{
					MessageID:       m.MessageID,
					ActionMessageID: part.GetActionMessageID(),
				},
				ThumbnailMediaID: thumbID,
				requireDBRow:     true,
			})
		}
	}
}

func (gc *GMClient) ConvertGoogleMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, m *libgm.WrappedMessage, allowMergeCaption bool) *bridgev2.ConvertedMessage {
	return gc.convertGoogleMessage(ctx, portal, intent, m, allowMergeCaption, nil, nil)
}

func (gc *GMClient) convertGoogleMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, m *libgm.WrappedMessage, allowMergeCaption bool, existing DBMessages, pendingFullMedia *[]fullMediaRequest) *bridgev2.ConvertedMessage {
	log := zerolog.Ctx(ctx)
	var cm bridgev2.ConvertedMessage
	dontBridge := shouldIgnoreStatus(m.GetMessageStatus().GetStatus(), portal.RoomType == database.RoomTypeDM)
	if m.GetReplyMessage() != nil {
		cm.ReplyTo = &networkid.MessageOptionalPartID{
			MessageID: gc.MakeMessageID(m.GetReplyMessage().GetMessageID()),
		}
	}
	textPart, newTextHash := getTextPart(m.Message)
	if textPart != nil {
		textPart.DontBridge = dontBridge
		if !dontBridge && len(textPart.Content.BeeperLinkPreviews) > 0 {
			gc.addLinkPreviewImage(ctx, m.Message, textPart.Content.BeeperLinkPreviews[0])
		}
		cm.Parts = append(cm.Parts, textPart)
	}
	willMergeCaption := false
	if allowMergeCaption && textPart != nil {
		mediaPartCount := 0
		for _, part := range m.MessageInfo {
			if data, ok := part.GetData().(*gmproto.MessageInfo_MediaContent); ok && !isUnsupportedRBMMedia(data.MediaContent) {
				mediaPartCount++
			}
		}
		willMergeCaption = mediaPartCount == 1
	}
	isFirstPart := textPart == nil
	for _, part := range m.MessageInfo {
		data, ok := part.GetData().(*gmproto.MessageInfo_MediaContent)
		if !ok || isUnsupportedRBMMedia(data.MediaContent) {
			continue
		}
		var content event.MessageEventContent
		dbMeta := &MessageMetadata{
			Type:        m.GetMessageStatus().GetStatus(),
			MessageType: m.GetType(),
			MediaPartID: part.GetActionMessageID(),
		}
		partID := networkid.PartID(part.GetActionMessageID())
		if isFirstPart {
			partID = ""
			dbMeta.GlobalPartCount = len(m.MessageInfo)
			dbMeta.GlobalMediaStatus = downloadPendingStatusMessage(m.GetMessageStatus().GetStatus())
			isFirstPart = false
		}
		var existingPart *database.Message
		if len(existing) > 0 {
			existingPart = existing.findMediaPart(part.GetActionMessageID())
		}
		if data.MediaContent.MediaID == "" && existingPart != nil {
			oldMeta := existingPart.Metadata.(*MessageMetadata)
			var canPreserve bool
			if willMergeCaption {
				textMeta := textPart.DBMetadata.(*MessageMetadata)
				canPreserve = existingPart.PartID == "" &&
					oldMeta.TextHash == newTextHash &&
					oldMeta.HasLinkPreview == textMeta.HasLinkPreview &&
					oldMeta.GlobalMediaStatus == textMeta.GlobalMediaStatus
			} else {
				canPreserve = existingPart.PartID == partID &&
					oldMeta.TextHash == "" &&
					oldMeta.GlobalMediaStatus == dbMeta.GlobalMediaStatus
			}
			if canPreserve && oldMeta.MediaID != "" && !oldMeta.MediaPending && !oldMeta.MediaFailed {
				dbMeta.MediaID = oldMeta.MediaID
				dbMeta.MediaIsThumbnail = oldMeta.MediaIsThumbnail
				if gc.Main.directMedia {
					dbMeta.MediaKey, dbMeta.MediaMIME = oldMeta.MediaKey, oldMeta.MediaMIME
				}
				thumbID := data.MediaContent.GetThumbnailMediaID()
				if oldMeta.isThumbnailRow(thumbID) &&
					thumbID != "" &&
					isCompletedMessageStatus(m.GetMessageStatus().GetStatus()) &&
					time.Since(time.UnixMicro(m.GetTimestamp())) < pendingMediaMaxAge {
					req := fullMediaRequest{
						fullMediaRequestKey: fullMediaRequestKey{
							MessageID:       m.MessageID,
							ActionMessageID: part.GetActionMessageID(),
						},
						ThumbnailMediaID: thumbID,
						requireDBRow:     pendingFullMedia != nil,
					}
					if pendingFullMedia != nil {
						*pendingFullMedia = append(*pendingFullMedia, req)
					} else {
						go gc.requestFullMedia(req)
					}
				}
				content = event.MessageEventContent{MsgType: event.MsgFile}
				cm.Parts = append(cm.Parts, &bridgev2.ConvertedMessagePart{
					ID:         partID,
					Type:       event.EventMessage,
					Content:    &content,
					DBMetadata: dbMeta,
					DontBridge: true,
				})
				continue
			}
		}
		if data.MediaContent.MediaID == "" && data.MediaContent.ThumbnailMediaID == "" {
			dbMeta.MediaPending = true
			content = event.MessageEventContent{
				MsgType: event.MsgNotice,
				Body:    fmt.Sprintf("Waiting for attachment %s", data.MediaContent.GetMediaName()),
			}
			if !dontBridge &&
				isCompletedMessageStatus(m.GetMessageStatus().GetStatus()) &&
				time.Since(time.UnixMicro(m.GetTimestamp())) < pendingMediaMaxAge {
				gc.schedulePendingMediaRequest(m.MessageID, part.GetActionMessageID())
			}
		} else if contentPtr, mediaID, isThumbnail, err := gc.convertGoogleMedia(ctx, portal, intent, m.MessageID, data.MediaContent, dbMeta); err != nil {
			dbMeta.MediaFailed = isPermanentMediaError(err)
			dbMeta.MediaPending = !dbMeta.MediaFailed
			dbMeta.MediaID = mediaID
			log.Err(err).Msg("Failed to copy attachment")
			content = event.MessageEventContent{
				MsgType: event.MsgNotice,
				Body:    fmt.Sprintf("Failed to transfer attachment %s", data.MediaContent.GetMediaName()),
			}
		} else {
			dbMeta.MediaID = mediaID
			dbMeta.MediaIsThumbnail = isThumbnail
			log.Debug().
				Str("part_id", part.GetActionMessageID()).
				Str("media_id", mediaID).
				Bool("is_thumbnail", isThumbnail).
				Bool("direct_media", len(dbMeta.MediaKey) > 0).
				Msg("Converted media from Google Messages")
			if isThumbnail {
				req := fullMediaRequest{
					fullMediaRequestKey: fullMediaRequestKey{
						MessageID:       m.MessageID,
						ActionMessageID: part.GetActionMessageID(),
					},
					ThumbnailMediaID: mediaID,
					requireDBRow:     pendingFullMedia != nil,
				}
				if pendingFullMedia != nil {
					*pendingFullMedia = append(*pendingFullMedia, req)
				} else {
					go gc.requestFullMedia(req)
				}
			}
			content = *contentPtr
		}
		cm.Parts = append(cm.Parts, &bridgev2.ConvertedMessagePart{
			ID:         partID,
			Type:       event.EventMessage,
			Content:    &content,
			DBMetadata: dbMeta,
			DontBridge: dontBridge,
		})
	}
	if allowMergeCaption && textPart != nil && cm.MergeCaption() {
		cm.Parts[0].ID = ""
		mergedMeta := cm.Parts[0].DBMetadata.(*MessageMetadata)
		textMeta := textPart.DBMetadata.(*MessageMetadata)
		mergedMeta.GlobalMediaStatus = textMeta.GlobalMediaStatus
		mergedMeta.GlobalPartCount = textMeta.GlobalPartCount
		mergedMeta.TextHash = textMeta.TextHash
		mergedMeta.HasLinkPreview = textMeta.HasLinkPreview
	}
	if m.Data != nil && base64.StdEncoding.EncodedLen(len(m.Data)) < 8192 && len(cm.Parts) > 0 {
		extra := cm.Parts[0].Extra
		if extra == nil {
			extra = make(map[string]any)
		}
		extra["fi.mau.gmessages.raw_debug_data"] = base64.StdEncoding.EncodeToString(m.Data)
		cm.Parts[0].Extra = extra
	}
	return &cm
}

func (gc *GMClient) convertGoogleMedia(
	ctx context.Context,
	portal *bridgev2.Portal,
	intent bridgev2.MatrixAPI,
	messageID string,
	msg *gmproto.MediaContent,
	dbMeta *MessageMetadata,
) (content *event.MessageEventContent, mediaID string, isThumbnail bool, mainErr error) {
	content = &event.MessageEventContent{
		MsgType: event.MsgFile,
		Body:    msg.MediaName,
		Info: &event.FileInfo{
			MimeType: libgm.FormatToMediaType[msg.GetFormat()].Format,
		},
	}
	mediaClass, _, _ := strings.Cut(content.Info.MimeType, "/")
	var senderMime string
	if mediaClass == "" {
		switch msg.GetFormat() {
		case gmproto.MediaFormats_AUDIO_UNSPECIFIED:
			mediaClass = "audio"
		case gmproto.MediaFormats_VIDEO_UNSPECIFIED:
			mediaClass = "video"
		case gmproto.MediaFormats_IMAGE_UNSPECIFIED:
			mediaClass = "image"
		}
		senderClass, _, ok := strings.Cut(msg.GetMimeType(), "/")
		if ok && msg.MediaID != "" && msg.GetMimeType() != "application/octet-stream" && (mediaClass == "" || mediaClass == senderClass) {
			senderMime = msg.GetMimeType()
			mediaClass = senderClass
		}
	}
	var needAudioConvert bool
	switch mediaClass {
	case "image":
		content.MsgType = event.MsgImage
		content.Info.Width = int(msg.GetDimensions().GetWidth())
		content.Info.Height = int(msg.GetDimensions().GetHeight())
	case "video":
		content.MsgType = event.MsgVideo
		content.Info.Width = int(msg.GetDimensions().GetWidth())
		content.Info.Height = int(msg.GetDimensions().GetHeight())
		// TODO convert weird formats to mp4
	case "audio":
		content.MsgType = event.MsgAudio
		if content.Info.MimeType != "audio/ogg" && ffmpeg.Supported() {
			needAudioConvert = true
		}
		content.MSC3245Voice = &event.MSC3245Voice{}
	}
	if directMIME := cmp.Or(content.Info.MimeType, senderMime); gc.Main.directMedia && msg.MediaID != "" && dbMeta.MediaPartID != "" && directMIME != "" && !needAudioConvert {
		directID := encodeDirectMediaID(gc.UserLogin.ID, messageID, dbMeta.MediaPartID, msg.MediaID)
		content.URL, content.File, mainErr = portal.Bridge.GenerateContentURI(ctx, portal.MXID, directID)
		if mainErr == nil {
			content.Info.MimeType = directMIME
			dbMeta.MediaKey, dbMeta.MediaMIME = msg.DecryptionKey, content.Info.MimeType
			dbMeta.MediaIDs = []string{msg.MediaID}
			content.Info.Size = int(msg.Size)
			if !strings.ContainsRune(content.Body, '.') {
				content.Body += exmime.ExtensionFromMimetype(content.Info.MimeType)
			}
			return content, msg.MediaID, false, nil
		}
		zerolog.Ctx(ctx).Warn().Err(mainErr).Msg("Failed to generate direct media URI, falling back to reupload")
	}
	requireFile := content.Info.MimeType == "" || needAudioConvert
	mediaID = cmp.Or(msg.MediaID, msg.ThumbnailMediaID)
	content.URL, content.File, mainErr = intent.UploadMediaStream(ctx, portal.MXID, msg.Size, requireFile, func(file io.Writer) (*bridgev2.FileStreamResult, error) {
		var data io.ReadCloser
		var err error
		if msg.MediaID != "" {
			mediaID = msg.MediaID
			data, _, err = gc.Client.DownloadMedia(ctx, msg.MediaID, msg.DecryptionKey)
		} else if msg.ThumbnailMediaID != "" {
			mediaID = msg.ThumbnailMediaID
			data, _, err = gc.Client.DownloadMedia(ctx, msg.ThumbnailMediaID, msg.ThumbnailDecryptionKey)
			isThumbnail = true
		} else if len(msg.GetMediaData()) > 0 {
			mediaID = "inline"
			data = io.NopCloser(bytes.NewReader(msg.GetMediaData()))
		} else {
			err = fmt.Errorf("no media ID found")
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
		}
		n, err := io.Copy(file, data)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
		}
		content.Info.Size = int(n)
		var replPath string
		if needAudioConvert {
			osFile := file.(*os.File)
			_ = osFile.Close()
			replPath, err = ffmpeg.ConvertPath(ctx, osFile.Name(), ".ogg", []string{}, []string{"-c:a", "libopus"}, true)
			if err != nil {
				return nil, fmt.Errorf("%w (%s to ogg): %w", bridgev2.ErrMediaConvertFailed, content.Info.MimeType, err)
			}
			info, err := os.Stat(replPath)
			if err != nil {
				return nil, fmt.Errorf("failed to get info of converted file: %w", err)
			}
			content.Body += ".ogg"
			content.Info.MimeType = "audio/ogg"
			content.Info.Size = int(info.Size())
		} else if content.Info.MimeType == "" {
			header := make([]byte, 512)
			m, err := file.(*os.File).ReadAt(header, 0)
			if err != nil {
				return nil, fmt.Errorf("failed to read file header: %w", err)
			}
			content.Info.MimeType = http.DetectContentType(header[:m])
			if senderMime != "" && content.Info.MimeType == "application/octet-stream" {
				content.Info.MimeType = senderMime
			}
		}
		if !strings.ContainsRune(content.Body, '.') {
			content.Body += exmime.ExtensionFromMimetype(content.Info.MimeType)
		}
		return &bridgev2.FileStreamResult{
			ReplacementFile: replPath,
			FileName:        content.Body,
			MimeType:        content.Info.MimeType,
		}, nil
	})
	if mainErr != nil && !errors.Is(mainErr, bridgev2.ErrMediaDownloadFailed) && !errors.Is(mainErr, bridgev2.ErrMediaConvertFailed) {
		mainErr = fmt.Errorf("%w: %w", bridgev2.ErrMediaReuploadFailed, mainErr)
	}
	return
}

func isPermanentMediaError(err error) bool {
	var httpErr events.HTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.Resp.StatusCode {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusGone:
			return true
		}
	}
	return errors.Is(err, bridgev2.ErrMediaTooLarge) || errors.Is(err, bridgev2.ErrMediaConvertFailed)
}

const (
	pendingMediaRequestDelay       = 1 * time.Minute
	pendingMediaMaxAge             = 24 * time.Hour
	fullMediaRetryCooldown         = 1 * time.Minute
	maxConcurrentFullMediaRequests = 4
)

type fullMediaRequestKey struct {
	MessageID       string
	ActionMessageID string
}

type fullMediaRequestState struct {
	inFlight  bool
	succeeded bool
	failedAt  time.Time
}

type fullMediaRequest struct {
	fullMediaRequestKey
	ThumbnailMediaID string
	forceRetry       bool
	requireDBRow     bool
}

func isCompletedMessageStatus(status gmproto.MessageStatusType) bool {
	switch status {
	case gmproto.MessageStatusType_OUTGOING_COMPLETE, gmproto.MessageStatusType_OUTGOING_DELIVERED, gmproto.MessageStatusType_OUTGOING_DISPLAYED,
		gmproto.MessageStatusType_INCOMING_COMPLETE, gmproto.MessageStatusType_INCOMING_DELIVERED, gmproto.MessageStatusType_INCOMING_DISPLAYED:
		return true
	default:
		return false
	}
}

func (gc *GMClient) schedulePendingMediaRequest(messageID, actionMessageID string) {
	if actionMessageID == "" {
		return
	}
	key := fullMediaRequestKey{MessageID: messageID, ActionMessageID: actionMessageID}
	if !gc.pendingMediaReqs.Add(key) {
		return
	}
	time.AfterFunc(pendingMediaRequestDelay, func() {
		gc.requestPendingMedia(key)
	})
}

func (gc *GMClient) requestPendingMedia(key fullMediaRequestKey) {
	defer gc.pendingMediaReqs.Remove(key)
	cli := gc.Client
	if cli == nil || !cli.IsLoggedIn() {
		return
	}
	log := gc.UserLogin.Log.With().
		Str("action", "request pending media").
		Str("message_id", key.MessageID).
		Str("part_id", key.ActionMessageID).
		Logger()
	bgCtx := log.WithContext(gc.Main.br.BackgroundCtx)
	parts, err := gc.Main.br.DB.Message.GetAllPartsByID(bgCtx, gc.UserLogin.ID, gc.MakeMessageID(key.MessageID))
	if err != nil {
		log.Err(err).Msg("Failed to check message parts before requesting pending media")
		return
	}
	part := DBMessages(parts).findMediaPart(key.ActionMessageID)
	if part == nil {
		return
	}
	meta := part.Metadata.(*MessageMetadata)
	if !meta.MediaPending || meta.MediaID != "" {
		return
	}
	reqCtx := gc.fullMediaContext()
	if reqCtx == nil {
		return
	}
	select {
	case gc.fullMediaSem <- struct{}{}:
		defer func() { <-gc.fullMediaSem }()
	case <-reqCtx.Done():
		return
	}
	if !cli.IsLoggedIn() || !gc.PhoneResponding.Load() || reqCtx.Err() != nil {
		return
	}
	msg, err := cli.GetFullSizeImageBackground(log.WithContext(reqCtx), key.MessageID, key.ActionMessageID)
	if err != nil {
		if reqCtx.Err() != nil {
			log.Debug().Err(err).Msg("Cancelled pending media request")
			return
		}
		log.Err(err).Msg("Failed to request pending media")
		return
	}
	log.Debug().Msg("Requested pending media")
	gc.queueFetchedFullMedia(bgCtx, msg, key.MessageID, key.ActionMessageID)
}

func (gc *GMClient) queueFetchedFullMedia(ctx context.Context, msg *gmproto.Message, messageID, actionMessageID string) bool {
	if msg == nil ||
		msg.GetMessageID() != messageID ||
		msg.GetConversationID() == "" ||
		msg.GetMessageStatus().GetStatus() == gmproto.MessageStatusType_MESSAGE_DELETED {
		return false
	}
	var mediaID string
	for _, part := range msg.GetMessageInfo() {
		if part.GetActionMessageID() == actionMessageID {
			mediaID = part.GetMediaContent().GetMediaID()
			break
		}
	}
	if mediaID == "" {
		return false
	}
	parts, err := gc.Main.br.DB.Message.GetAllPartsByID(ctx, gc.UserLogin.ID, gc.MakeMessageID(messageID))
	if err != nil {
		return false
	}
	existingPart := DBMessages(parts).findMediaPart(actionMessageID)
	if existingPart == nil {
		return false
	}
	existingMeta := existingPart.Metadata.(*MessageMetadata)
	if existingMeta.MediaID == mediaID || (!existingMeta.MediaIsThumbnail && slices.Contains(existingMeta.MediaIDs, mediaID)) {
		return true
	}
	wrapped := &libgm.WrappedMessage{
		Message: msg,
	}
	gc.runInMessageOrder(func() {
		gc.deduplicateDMBeforePortalCreation(ctx, wrapped)
		gc.Main.br.QueueRemoteEvent(gc.UserLogin, &MessageEvent{
			WrappedMessage: wrapped,
			g:              gc,
		})
	})
	return true
}

func (gc *GMClient) fullMediaContextLocked() context.Context {
	if gc.fullMediaDisconnected || !gc.PhoneResponding.Load() {
		return nil
	}
	if gc.fullMediaCtx == nil || gc.fullMediaCtx.Err() != nil {
		gc.fullMediaCtx, gc.fullMediaCancel = context.WithCancel(gc.Main.br.BackgroundCtx)
	}
	return gc.fullMediaCtx
}

func (gc *GMClient) fullMediaContext() context.Context {
	gc.fullMediaLock.Lock()
	defer gc.fullMediaLock.Unlock()
	return gc.fullMediaContextLocked()
}

func (gc *GMClient) cancelFullMediaRequests(disconnect bool) {
	gc.fullMediaLock.Lock()
	if disconnect {
		gc.fullMediaDisconnected = true
	}
	if gc.fullMediaCancel != nil {
		gc.fullMediaCancel()
		gc.fullMediaCancel = nil
		gc.fullMediaCtx = nil
	}
	gc.fullMediaLock.Unlock()
}

func (gc *GMClient) deferFullMediaRequestLocked(req fullMediaRequest) {
	if existing, ok := gc.fullMediaDeferred[req.fullMediaRequestKey]; ok {
		req.forceRetry = req.forceRetry || existing.forceRetry
		if req.ThumbnailMediaID == "" {
			req.ThumbnailMediaID = existing.ThumbnailMediaID
		}
	}
	req.requireDBRow = true
	gc.fullMediaDeferred[req.fullMediaRequestKey] = req
}

func (gc *GMClient) replayDeferredFullMediaRequests() {
	gc.fullMediaLock.Lock()
	if gc.fullMediaDisconnected || !gc.PhoneResponding.Load() || len(gc.fullMediaDeferred) == 0 {
		gc.fullMediaLock.Unlock()
		return
	}
	reqs := make([]fullMediaRequest, 0, len(gc.fullMediaDeferred))
	for _, req := range gc.fullMediaDeferred {
		reqs = append(reqs, req)
	}
	clear(gc.fullMediaDeferred)
	gc.fullMediaLock.Unlock()
	gc.startFullMediaRequests(reqs)
}

func (gc *GMClient) startFullMediaRequests(reqs []fullMediaRequest) {
	for _, req := range reqs {
		go gc.requestFullMedia(req)
	}
}

func (gc *GMClient) requestFullMedia(req fullMediaRequest) {
	if req.ActionMessageID == "" {
		return
	}
	cli := gc.Client
	if cli == nil || !cli.IsLoggedIn() {
		return
	}
	log := gc.UserLogin.Log.With().
		Str("action", "request full size media").
		Str("message_id", req.MessageID).
		Str("part_id", req.ActionMessageID).
		Logger()

	gc.fullMediaLock.Lock()
	st := gc.fullMediaStates[req.fullMediaRequestKey]
	if st.inFlight || (!req.forceRetry && (st.succeeded || (!st.failedAt.IsZero() && time.Since(st.failedAt) < fullMediaRetryCooldown))) {
		gc.fullMediaLock.Unlock()
		if st.succeeded {
			log.Debug().Msg("Not re-requesting full size media")
		}
		return
	}
	ctx := gc.fullMediaContextLocked()
	if ctx == nil {
		gc.deferFullMediaRequestLocked(req)
		gc.fullMediaLock.Unlock()
		return
	}
	delete(gc.fullMediaDeferred, req.fullMediaRequestKey)
	gc.fullMediaStates[req.fullMediaRequestKey] = fullMediaRequestState{inFlight: true}
	gc.fullMediaLock.Unlock()

	var finalState fullMediaRequestState
	var saveState bool
	var deferRetry bool
	defer func() {
		var replayNow bool
		gc.fullMediaLock.Lock()
		if saveState {
			gc.fullMediaStates[req.fullMediaRequestKey] = finalState
		} else {
			delete(gc.fullMediaStates, req.fullMediaRequestKey)
			if deferRetry && cli.IsLoggedIn() && gc.Main.br.BackgroundCtx.Err() == nil {
				if !gc.fullMediaDisconnected && gc.PhoneResponding.Load() {
					replayNow = true
				} else {
					gc.deferFullMediaRequestLocked(req)
				}
			}
		}
		gc.fullMediaLock.Unlock()
		if replayNow {
			req.requireDBRow = true
			go gc.requestFullMedia(req)
		}
	}()

	select {
	case gc.fullMediaSem <- struct{}{}:
		defer func() { <-gc.fullMediaSem }()
	case <-ctx.Done():
		deferRetry = true
		return
	}

	if ctx.Err() != nil || !gc.PhoneResponding.Load() {
		deferRetry = true
		return
	}
	if !cli.IsLoggedIn() {
		return
	}
	reqCtx := log.WithContext(ctx)
	if parts, err := gc.Main.br.DB.Message.GetAllPartsByID(reqCtx, gc.UserLogin.ID, gc.MakeMessageID(req.MessageID)); err == nil {
		existingPart := DBMessages(parts).findMediaPart(req.ActionMessageID)
		if existingPart == nil {
			if req.requireDBRow {
				return
			}
		} else {
			existingMeta := existingPart.Metadata.(*MessageMetadata)
			if !existingMeta.isThumbnailRow(req.ThumbnailMediaID) {
				if existingMeta.MediaID != "" && !existingMeta.MediaPending && !existingMeta.MediaFailed {
					finalState = fullMediaRequestState{succeeded: true}
					saveState = true
				}
				return
			}
		}
	}
	msg, err := cli.GetFullSizeImageBackground(reqCtx, req.MessageID, req.ActionMessageID)
	if err != nil {
		if ctx.Err() != nil {
			deferRetry = true
			log.Debug().Err(err).Msg("Cancelled full media request")
			return
		}
		finalState = fullMediaRequestState{failedAt: time.Now()}
		saveState = true
		log.Err(err).Msg("Failed to request full media")
		return
	}
	log.Debug().Msg("Requested full size media")
	if gc.queueFetchedFullMedia(log.WithContext(gc.Main.br.BackgroundCtx), msg, req.MessageID, req.ActionMessageID) {
		finalState = fullMediaRequestState{succeeded: true}
	} else {
		finalState = fullMediaRequestState{failedAt: time.Now()}
	}
	saveState = true
}
