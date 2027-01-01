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
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/util/exsync"
	"go.mau.fi/util/jsontime"
	"golang.org/x/sync/singleflight"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"

	"go.mau.fi/mautrix-gmessages/pkg/connector/gmdb"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

type conversationMeta struct {
	markedSpamAt          time.Time
	cancelPendingBackfill atomic.Pointer[context.CancelFunc]
	resyncGen             atomic.Uint64
	newestGen             atomic.Uint64
	newestConvTS          int64
	unread                bool
	readUpTo              string
	readUpToTS            time.Time

	queuedMessages    []string
	queuedMessageNext int
	queuedMessageGen  uint64
}

type GMClient struct {
	Main      *GMConnector
	UserLogin *bridgev2.UserLogin
	Client    *libgm.Client
	Meta      *UserLoginMetadata

	fullMediaSem               chan struct{}
	fullMediaLock              sync.Mutex
	fullMediaStates            map[fullMediaRequestKey]fullMediaRequestState
	fullMediaDeferred          map[fullMediaRequestKey]fullMediaRequest
	fullMediaCtx               context.Context
	fullMediaCancel            context.CancelFunc
	fullMediaDisconnected      bool
	pendingMediaReqs           *exsync.Set[fullMediaRequestKey]
	directMediaRefreshes       singleflight.Group
	directMediaRefreshWaiters  *exsync.Map[fullMediaRequestKey, chan *gmproto.MediaContent]
	directMediaRefreshFailures *exsync.Map[fullMediaRequestKey, directMediaRefreshFailure]

	longPollingError         error
	browserInactiveType      status.BridgeStateErrorCode
	SwitchedToGoogleLogin    bool
	batteryLow               bool
	mobileData               bool
	PhoneResponding          atomic.Bool
	ready                    bool
	sessionID                string
	batteryLowAlertSent      time.Time
	didHackySetActive        bool
	noDataReceivedRecently   bool
	lastDataReceived         time.Time
	syncingConversations     atomic.Bool
	syncingMobileDatabase    atomic.Bool
	pushThrottled            atomic.Bool
	pushThrottleStarted      time.Time
	pushThrottleAnchor       time.Time
	lastPushThrottleEnd      time.Time
	pendingSendResyncPending atomic.Bool
	phoneHasNoSIM            atomic.Bool
	stallRecoveryRunning     atomic.Bool
	phoneCheckRunning        atomic.Bool
	lastConversationList     atomic.Int64
	pushStreamGen            atomic.Uint64
	pushStreamStart          atomic.Int64
	avatarFetchTimedOutAt    atomic.Int64

	lastAggressiveSetActive   atomic.Int64
	aggressiveSetActiveStreak atomic.Int32
	aggressiveSetActiveGen    atomic.Uint64

	chatInfoCache        *exsync.Map[string, *gmproto.Conversation]
	chatInfoFetchFailed  *exsync.Map[string, time.Time]
	chatInfoErrors       *exsync.Map[string, chatInfoError]
	conversationMeta     map[string]*conversationMeta
	conversationMetaLock sync.Mutex

	dmsByPhone map[string]*gmdb.DirectConversation
	dmsByConv  map[networkid.PortalID]*gmdb.DirectConversation
	dmsLock    sync.Mutex

	pendingSends     map[networkid.TransactionID]pendingSend
	pendingSendsLock sync.Mutex

	messageQueue     chan func()
	stopMessageQueue atomic.Pointer[context.CancelFunc]
	stopChatListSync atomic.Pointer[context.CancelFunc]

	contactsFetchLock  sync.Mutex
	contactsFetch      *contactFetch
	contactsLock       sync.RWMutex
	contactsFetchedAt  time.Time
	cachedContacts     []*gmproto.Contact
	contactsByNumber   map[string]*gmproto.Contact
	contactsNextPage   string
	contactPageTokens  map[string]struct{}
	contactsRefreshing atomic.Bool

	stickerLock           sync.Mutex
	stickerPacks          []*gmproto.StickerPack
	stickerPacksFetchedAt time.Time

	// cookieLock orders saving updated cookies against clearing or replacing them
	cookieLock sync.Mutex
}

var _ bridgev2.NetworkAPI = &GMClient{}
var _ bridgev2.OutgoingTimeoutSuppressingNetworkAPI = &GMClient{}

func (gc *GMClient) SuppressOutgoingTimeouts() bool {
	return gc.pushThrottled.Load()
}

func (gc *GMConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	gcli := &GMClient{
		Main:      gc,
		UserLogin: login,
		Meta:      login.Metadata.(*UserLoginMetadata),

		longPollingError:    errors.New("not connected"),
		fullMediaSem:        make(chan struct{}, maxConcurrentFullMediaRequests),
		fullMediaStates:     make(map[fullMediaRequestKey]fullMediaRequestState),
		fullMediaDeferred:   make(map[fullMediaRequestKey]fullMediaRequest),
		pendingMediaReqs:    exsync.NewSet[fullMediaRequestKey](),
		conversationMeta:    make(map[string]*conversationMeta),
		chatInfoCache:       exsync.NewMap[string, *gmproto.Conversation](),
		chatInfoFetchFailed: exsync.NewMap[string, time.Time](),
		chatInfoErrors:      exsync.NewMap[string, chatInfoError](),
		pendingSends:        make(map[networkid.TransactionID]pendingSend),
		dmsByPhone:          make(map[string]*gmdb.DirectConversation),
		dmsByConv:           make(map[networkid.PortalID]*gmdb.DirectConversation),

		directMediaRefreshWaiters:  exsync.NewMap[fullMediaRequestKey, chan *gmproto.MediaContent](),
		directMediaRefreshFailures: exsync.NewMap[fullMediaRequestKey, directMediaRefreshFailure](),

		messageQueue: make(chan func(), 128),
	}
	gcli.PhoneResponding.Store(true)
	convs, err := gc.DB.DirectConversation.GetAll(ctx, login.ID)
	if err != nil {
		return err
	}
	emptyIDPortal := gcli.MakePortalID("")
	for _, conv := range convs {
		if conv.PortalID == emptyIDPortal {
			err = gc.DB.DirectConversation.Delete(ctx, conv)
			if err != nil {
				return err
			}
			continue
		}
		gcli.dmsByPhone[conv.PhoneNumber] = conv
		gcli.dmsByConv[conv.PortalID] = conv
	}
	gcli.NewClient()
	login.Client = gcli
	return nil
}

func (gc *GMClient) Connect(ctx context.Context) {
	gc.fullMediaLock.Lock()
	gc.fullMediaDisconnected = false
	gc.fullMediaLock.Unlock()
	gc.resetPushStream()
	gc.pushThrottled.Store(false)
	gc.pushThrottleStarted = time.Time{}
	gc.pushThrottleAnchor = time.Time{}
	gc.lastPushThrottleEnd = time.Time{}
	go gc.handleMessageQueue(ctx)
	if gc.Client == nil {
		gc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      GMNotLoggedIn,
			UserAction: status.UserActionRelogin,
		})
		return
	} else if gc.Meta.Session.IsGoogleAccount() && !gc.Meta.Session.HasCookies() {
		gc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      GMNotLoggedInCanReauth,
			UserAction: status.UserActionRelogin,
		})
		return
	} else if gc.Meta.Session.IsGoogleAccount() && gc.Meta.Session.HasCookies() && gc.Meta.Session.PairingID == uuid.Nil {
		gc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      GMNotLoggedInCanRepair,
			UserAction: status.UserActionRelogin,
		})
		return
	} else if gc.Meta.Session.TachyonAuthToken == nil {
		gc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      GMNotLoggedIn,
			UserAction: status.UserActionRelogin,
		})
		return
	}
	gc.deleteEmptyIDPortal(ctx)
	if gc.Meta.LoggedInAt.IsZero() {
		gc.Meta.LoggedInAt = jsontime.UnixNow()
		if err := gc.UserLogin.Save(ctx); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to save login time")
		}
	}
	err := gc.Client.FetchConfig(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to fetch config")
		/*gc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      GMConfigFetchFailed,
			Info: map[string]any{
				"go_error": err.Error(),
			},
		})
		return*/
	} else if gc.Meta.Session.IsGoogleAccount() && gc.Client.Config.GetDeviceInfo().GetEmail() == "" {
		zerolog.Ctx(ctx).Error().Msg("No email in config, invalidating session")
		go gc.invalidateSession(ctx, status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      GMLoggedOutNoEmailInConfig,
			UserAction: status.UserActionRelogin,
		}, false, true)
		return
	}
	err = gc.Client.Connect(ctx)
	if err == nil {
		gc.replayDeferredFullMediaRequests()
	} else if !gc.invalidateSessionIfCredentialError(ctx, err) {
		gc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      GMConnectionFailed,
			Info: map[string]any{
				"go_error": err.Error(),
			},
		})
	}
}

func (gc *GMClient) deleteEmptyIDPortal(ctx context.Context) {
	portalKey := gc.MakePortalKey("")
	portal, err := gc.Main.br.GetExistingPortalByKey(ctx, portalKey)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to check for portal with empty conversation ID")
		return
	} else if portal == nil {
		return
	}
	zerolog.Ctx(ctx).Info().
		Stringer("portal_mxid", portal.MXID).
		Msg("Deleting portal with empty conversation ID")
	if portal.MXID == "" {
		err = portal.Delete(ctx)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to delete roomless portal with empty conversation ID")
		}
		return
	}
	gc.Main.br.QueueRemoteEvent(gc.UserLogin, &simplevent.ChatDelete{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatDelete,
			PortalKey: portalKey,
		},
		OnlyForMe: true,
	})
}

func (gc *GMClient) Disconnect() {
	gc.longPollingError = errors.New("not connected")
	gc.PhoneResponding.Store(true)
	gc.batteryLow = false
	gc.SwitchedToGoogleLogin = false
	gc.ready = false
	gc.browserInactiveType = ""
	gc.pushThrottled.Store(false)
	gc.cancelFullMediaRequests(true)
	if cancel := gc.stopChatListSync.Swap(nil); cancel != nil {
		(*cancel)()
	}
	gc.lastAggressiveSetActive.Store(0)
	gc.aggressiveSetActiveStreak.Store(0)
	gc.aggressiveSetActiveGen.Add(1)
	if cli := gc.Client; cli != nil {
		cli.Disconnect()
	}
}

func (gc *GMClient) ResetClient() {
	gc.Disconnect()
	if cli := gc.Client; cli != nil {
		cli.SetEventHandler(nil)
		gc.Client = nil
	}
	gc.NewClient()
}

func (gc *GMClient) NewClient() {
	sess := gc.Meta.Session
	if sess != nil {
		gc.Client = libgm.NewClient(
			sess,
			gc.Meta.PublicPushKeys(),
			gc.UserLogin.Log.With().Str("component", "libgm").Logger(),
			gc.Main.br.GetHTTPClientSettings(),
		)
		gc.Client.BrowserDetails = gc.Main.browserDetails
		gc.Client.SetPingInterval(gc.Main.Config.PingInterval)
		gc.Client.SetAlertTimeoutCount(gc.Main.Config.AlertTimeoutCount)
		gc.Client.SetDataReceiveCheckInterval(gc.Main.Config.DataReceiveCheckInterval)
		gc.Client.SetEventHandler(gc.handleGMEvent)
	}
}

func (gc *GMClient) IsLoggedIn() bool {
	return gc.Client.IsLoggedIn()
}

func (gc *GMClient) LogoutRemote(ctx context.Context) {
	if cli := gc.Client; cli != nil {
		err := cli.Unpair(ctx)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to send unpair request")
		}
	}
	gc.Disconnect()
	gc.fullMediaLock.Lock()
	clear(gc.fullMediaStates)
	clear(gc.fullMediaDeferred)
	gc.fullMediaLock.Unlock()
	gc.cookieLock.Lock()
	gc.Meta.Session = nil
	gc.cookieLock.Unlock()
	gc.Client = nil
}

func (gc *GMClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	participantID, err := gc.ParseUserID(userID)
	return err == nil && (participantID == "1" || gc.Meta.IsSelfParticipantID(participantID))
}

func (gc *GMClient) GetSIM(portal *bridgev2.Portal) *gmproto.SIMCard {
	return gc.Meta.GetSIM(portal.Metadata.(*PortalMetadata).OutgoingID)
}
