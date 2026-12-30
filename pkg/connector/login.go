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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

const (
	LoginFlowIDGoogle = "google"
	LoginFlowIDQR     = "qr"
)

const (
	LoginStepIDQR       = "fi.mau.gmessages.qr"
	LoginStepIDGoogle   = "fi.mau.gmessages.google_account"
	LoginStepIDBotGuard = "fi.mau.gmessages.botguard"
	LoginStepIDEmoji    = "fi.mau.gmessages.emoji"
	LoginStepIDComplete = "fi.mau.gmessages.complete"
)

const loginFieldBotGuardToken = "botguard_token"

const (
	pairingErrMsgNoDevices           = "No devices found. Make sure you've enabled account pairing in the Google Messages app on your phone."
	pairingErrPhoneNotResponding     = "Phone not responding. Make sure your phone is connected to the internet and that account pairing is enabled in the Google Messages app. You may need to keep the app open and/or disable battery optimizations."
	pairingErrMsgPhoneInactive       = "Google Messages on your phone hasn't connected to this Google account recently. Open Google Messages on your phone, tap your profile picture, then Device pairing, and make sure it's signed in with the same Google account. Then try again."
	pairingErrMsgPhoneNotFound       = "Your phone isn't ready for pairing. Open Google Messages on your phone, then try again. If you switched to a different phone, remove this account and add it again."
	pairingErrMsgIncorrectEmoji      = "Incorrect emoji chosen on phone, please try again"
	pairingErrMsgCallerNoPermission  = "Google didn't allow this account to pair with Google Messages for Web. This can happen with Google Workspace and supervised accounts, so try signing in with a personal Google account instead."
	pairingErrMsgAttestationRequired = "Google asked for an extra security check that can't be completed here for this account right now. Opening Google Messages on your phone and trying again later has worked for some people."
	pairingErrMsgCancelled           = "Pairing cancelled on phone"
	pairingErrMsgTimeout             = "Pairing timed out, please try again"
	pairingErrMsgSuperseded          = "A newer pairing request replaced this one, please try again"
	pairingErrMsgQRTimeout           = "Scanning QR code timed out, please try again"
	pairingErrMsgStartUnknown        = "Failed to start login"
	pairingErrMsgWaitUnknown         = "Failed to finish login"
	pairingErrMsgQRRefreshUnknown    = "Failed to refresh QR code"
)

var (
	ErrPairNoDevices           = bridgev2.RespError{Err: pairingErrMsgNoDevices, ErrCode: "FI.MAU.GMESSAGES.PAIR_NO_DEVICES", StatusCode: http.StatusBadRequest, LoginErrorKind: mautrix.LoginErrorKindUserAccount}
	ErrPairPhoneNotResponding  = bridgev2.RespError{Err: pairingErrPhoneNotResponding, ErrCode: "FI.MAU.GMESSAGES.PAIR_INIT_TIMEOUT", StatusCode: http.StatusBadRequest, LoginErrorKind: mautrix.LoginErrorKindUserAccount}
	ErrPairPhoneNotFound       = bridgev2.RespError{Err: pairingErrMsgPhoneNotFound, ErrCode: "FI.MAU.GMESSAGES.PAIR_PHONE_NOT_FOUND", StatusCode: http.StatusBadRequest, LoginErrorKind: mautrix.LoginErrorKindUserAccount}
	ErrPairPhoneInactive       = bridgev2.RespError{Err: pairingErrMsgPhoneInactive, ErrCode: "FI.MAU.GMESSAGES.PAIR_PHONE_INACTIVE", StatusCode: http.StatusBadRequest, LoginErrorKind: mautrix.LoginErrorKindUserAccount}
	ErrPairIncorrectEmoji      = bridgev2.RespError{Err: pairingErrMsgIncorrectEmoji, ErrCode: "FI.MAU.GMESSAGES.PAIR_INCORRECT_EMOJI", StatusCode: http.StatusBadRequest, LoginErrorKind: mautrix.LoginErrorKindUserInput}
	ErrPairCancelled           = bridgev2.ErrLoginCancelled.WithMessage(pairingErrMsgCancelled)
	ErrPairTimeout             = bridgev2.ErrLoginTimedOut.WithMessage(pairingErrMsgTimeout)
	ErrPairSuperseded          = bridgev2.ErrLoginCancelled.WithMessage(pairingErrMsgSuperseded)
	ErrPairQRTimeout           = bridgev2.ErrLoginTimedOut.WithMessage(pairingErrMsgQRTimeout)
	ErrPairCallerNoPermission  = bridgev2.RespError{Err: pairingErrMsgCallerNoPermission, ErrCode: "FI.MAU.GMESSAGES.ACCOUNT_CANT_PAIR", StatusCode: http.StatusBadRequest, LoginErrorKind: mautrix.LoginErrorKindUserAccount}
	ErrPairAttestationRequired = bridgev2.RespError{Err: pairingErrMsgAttestationRequired, ErrCode: "FI.MAU.GMESSAGES.PAIR_ATTESTATION_REQUIRED", StatusCode: http.StatusBadRequest, LoginErrorKind: mautrix.LoginErrorKindUnsupported}
	ErrPairStartUnknown        = bridgev2.RespError(mautrix.MUnknown.WithMessage(pairingErrMsgStartUnknown))
	ErrPairWaitUnknown         = bridgev2.RespError(mautrix.MUnknown.WithMessage(pairingErrMsgWaitUnknown))
	ErrPairQRRefreshUnknown    = bridgev2.RespError(mautrix.MUnknown.WithMessage(pairingErrMsgQRRefreshUnknown))
)

var LoginFlows = []bridgev2.LoginFlow{{
	Name:        msgFlowGoogleName.Message(),
	Description: msgFlowGoogleDescription.Message(),
	ID:          LoginFlowIDGoogle,
}, /*, {
	Name:        "QR",
	Description: "Pair by scanning a QR code on your phone",
	ID:          LoginFlowIDQR,
}*/}

func (gc *GMConnector) GetLoginFlows() []bridgev2.LoginFlow {
	return LoginFlows
}

func (gc *GMConnector) CreateLogin(ctx context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	switch flowID {
	case LoginFlowIDGoogle:
		return &GoogleLoginProcess{Main: gc, User: user}, nil
	case LoginFlowIDQR:
		return &QRLoginProcess{Main: gc, User: user, MaxAttempts: 6}, nil
	default:
		return nil, bridgev2.ErrInvalidLoginFlowID
	}
}

type QRLoginProcess struct {
	Main        *GMConnector
	User        *bridgev2.User
	Client      *libgm.Client
	PairSuccess chan *gmproto.PairedData
	PrevStart   time.Time
	MaxAttempts int

	bgCancel context.CancelFunc
}

var _ bridgev2.LoginProcessDisplayAndWait = (*QRLoginProcess)(nil)

func (ql *QRLoginProcess) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	ql.PairSuccess = make(chan *gmproto.PairedData)
	ql.Client = libgm.NewClient(
		libgm.NewAuthData(),
		nil,
		ql.User.Log.With().Str("component", "libgm").Str("parent_action", "qr pair").Logger(),
		ql.Main.br.GetHTTPClientSettings(),
	)
	ql.Client.BrowserDetails = ql.Main.browserDetails
	ql.Client.SetEventHandler(func(evt any) {
		ql.Client.Logger.Warn().Type("event_type", evt).Msg("Unexpected pre-pairing event")
	})
	callback := func(data *gmproto.PairedData) {
		ql.PairSuccess <- data
	}
	ql.Client.PairCallback.Store(&callback)
	err := ql.Client.FetchConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPairStartUnknown, err)
	}
	bgCtx, bgCancel := context.WithCancel(ql.Client.Logger.WithContext(ql.Main.br.BackgroundCtx))
	ql.bgCancel = bgCancel
	qr, err := ql.Client.StartLogin(bgCtx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPairStartUnknown, err)
	}
	ql.PrevStart = time.Now()
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeDisplayAndWait,
		StepID:       LoginStepIDQR,
		Instructions: msgStepQRInstructions.Message(),
		DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{
			Type: bridgev2.LoginDisplayTypeQR,
			Data: qr,
		},
	}, nil
}

func (ql *QRLoginProcess) Cancel() {
	if ql.Client != nil {
		ql.Client.Disconnect()
	}
	if c := ql.bgCancel; c != nil {
		c()
	}
}

const QRExpiryTime = 30 * time.Second

func (ql *QRLoginProcess) Wait(ctx context.Context) (*bridgev2.LoginStep, error) {
	after := time.NewTimer(time.Until(ql.PrevStart.Add(QRExpiryTime)))
	select {
	case data := <-ql.PairSuccess:
		defer func() {
			if c := ql.bgCancel; c != nil {
				c()
			}
		}()
		return ql.Main.finishLogin(ctx, ql.User, ql.Client, true, data.GetMobile().GetSourceID(), "", "")
	case <-after.C:
		ql.MaxAttempts--
		if ql.MaxAttempts <= 0 {
			ql.Cancel()
			return nil, ErrPairQRTimeout
		}
		newQR, err := ql.Client.RefreshPhoneRelay()
		if err != nil {
			ql.Cancel()
			return nil, fmt.Errorf("%w: %w", ErrPairQRRefreshUnknown, err)
		}
		ql.PrevStart = time.Now()
		return &bridgev2.LoginStep{
			Type:         bridgev2.LoginStepTypeDisplayAndWait,
			StepID:       LoginStepIDQR,
			Instructions: msgStepQRInstructions.Message(),
			DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{
				Type: bridgev2.LoginDisplayTypeQR,
				Data: newQR,
			},
		}, nil
	case <-ctx.Done():
		ql.Cancel()
		return nil, ctx.Err()
	}
}

type GoogleLoginProcess struct {
	Main      *GMConnector
	User      *bridgev2.User
	Client    *libgm.Client
	Sess      *libgm.PairingSession
	Override  *bridgev2.UserLogin
	canReauth bool

	botGuardAuthData *libgm.AuthData
	botGuardRetry    int32

	bgCancel context.CancelFunc
}

var (
	_ bridgev2.LoginProcessDisplayAndWait = (*GoogleLoginProcess)(nil)
	_ bridgev2.LoginProcessCookies        = (*GoogleLoginProcess)(nil)
	_ bridgev2.LoginProcessWithOverride   = (*GoogleLoginProcess)(nil)
)

var loginStepCookies *bridgev2.LoginStep

func init() {
	cookies := map[string]string{
		"OSID":             "messages.google.com",
		"SID":              ".google.com",
		"HSID":             ".google.com",
		"SSID":             ".google.com",
		"APISID":           ".google.com",
		"SAPISID":          ".google.com",
		"__Secure-1PSIDTS": ".google.com",
	}
	cookieFields := make([]bridgev2.LoginCookieField, len(cookies))
	i := 0
	for cookie, domain := range cookies {
		cookieFields[i] = bridgev2.LoginCookieField{
			ID:       cookie,
			Required: slices.Contains(libgm.RequiredCookies, cookie),
			Sources: []bridgev2.LoginCookieFieldSource{{
				Type:         bridgev2.LoginCookieTypeCookie,
				Name:         cookie,
				CookieDomain: domain,
			}},
		}
		i++
	}
	loginStepCookies = &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeCookies,
		StepID:       LoginStepIDGoogle,
		Instructions: msgStepCookiesInstructions.Message(),
		CookiesParams: &bridgev2.LoginCookiesParams{
			URL:            "https://accounts.google.com/AccountChooser?continue=https://messages.google.com/web/config",
			UserAgentHints: []bridgev2.UserAgentHint{bridgev2.UserAgentHintNative},
			Fields:         cookieFields,
		},
	}
}

var insecureCookies = map[string]bool{
	"APISID": true,
	"HSID":   true,
	"SIDCC":  true,
	"SID":    true,
}

var jsReadableCookies = map[string]bool{
	"__Secure-1PAPISID": true,
	"__Secure-3PAPISID": true,
	"APISID":            true,
	"SAPISID":           true,
	"SID":               true,
	"SIDCC":             true,
}

var nonDefaultCookieDomains = map[string]string{
	"__Secure-OSID": "messages.google.com",
	"OSID":          "messages.google.com",
}

func botguardLoginStep(cookieMap map[string]string) *bridgev2.LoginStep {
	initialCookies := make([]bridgev2.LoginCookie, 0, len(cookieMap))
	for name, value := range cookieMap {
		initialCookies = append(initialCookies, bridgev2.LoginCookie{
			Name:     name,
			Value:    value,
			Domain:   cmp.Or(nonDefaultCookieDomains[name], ".google.com"),
			Secure:   !insecureCookies[name],
			HTTPOnly: !jsReadableCookies[name],
		})
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeCookies,
		StepID:       LoginStepIDBotGuard,
		Instructions: msgStepBotGuardInstructions.Message(),
		CookiesParams: &bridgev2.LoginCookiesParams{
			URL:            "https://messages.google.com/web/config",
			UserAgentHints: []bridgev2.UserAgentHint{bridgev2.UserAgentHintNative},
			InitialCookies: initialCookies,
			Fields: []bridgev2.LoginCookieField{{
				ID:       loginFieldBotGuardToken,
				Required: true,
				Sources: []bridgev2.LoginCookieFieldSource{{
					Type: bridgev2.LoginCookieTypeSpecial,
					Name: "fi.mau.gmessages.botguard_token",
				}},
			}},
			ExtractJS:  libgm.BotGuardExtractJS,
			Hidden:     true,
			JSRequired: true,
		},
	}
}

func (gl *GoogleLoginProcess) Cancel() {
	if gl.Client != nil {
		err := gl.Client.CancelGaiaPairing(gl.Client.Logger.WithContext(gl.Main.br.BackgroundCtx), gl.Sess)
		if err != nil {
			gl.Client.Logger.Warn().Err(err).Msg("Failed to send gaia pairing cancel request")
		}
		gl.Client.Disconnect()
	}
	if c := gl.bgCancel; c != nil {
		c()
	}
}

func (gl *GoogleLoginProcess) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return loginStepCookies, nil
}

func (gl *GoogleLoginProcess) StartWithOverride(ctx context.Context, override *bridgev2.UserLogin) (*bridgev2.LoginStep, error) {
	gl.Override = override
	meta := override.Metadata.(*UserLoginMetadata)
	// Only allow reauth if the target login has crypto keys and was signed in with Google.
	if meta != nil && meta.Session != nil && meta.Session.TachyonAuthToken != nil && meta.Session.PairingID != uuid.Nil && meta.Session.Mobile != nil {
		gl.canReauth = true
	} else if meta != nil && meta.Session != nil && meta.Session.HasCookies() {
		step, err := gl.submitWithAuthData(ctx, meta.Session.CopyForRepair(), true, nil)
		if step != nil || err != nil {
			return step, err
		}
	}
	return loginStepCookies, nil
}

func (gl *GoogleLoginProcess) doOverrideLogin(ctx context.Context, cookies map[string]string) (*bridgev2.LoginStep, error) {
	meta := gl.Override.Metadata.(*UserLoginMetadata)
	cli := gl.Override.Client.(*GMClient)
	if meta.Session == nil {
		zerolog.Ctx(ctx).Warn().Msg("No session found for overriding login")
		return nil, nil
	}
	if cli.Client == nil {
		cli.NewClient()
	}
	if cli.Client == nil {
		zerolog.Ctx(ctx).Warn().Msg("Client wasn't created as expected for overriding login")
		return nil, nil
	}
	bgCtx := cli.Client.Logger.WithContext(gl.Main.br.BackgroundCtx)
	cli.cookieLock.Lock()
	defer cli.cookieLock.Unlock()
	meta.Session.SetCookies(cookies)
	zerolog.Ctx(ctx).Debug().Msg("Trying to re-authenticate existing pairing with new cookies")
	err := cli.Client.FetchConfig(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to fetch config after Google relogin")
	} else if cli.Client.Config.GetDeviceInfo().GetEmail() != meta.Session.Mobile.GetSourceID() {
		zerolog.Ctx(ctx).Err(err).
			Str("old_login", meta.Session.Mobile.GetSourceID()).
			Str("new_login", cli.Client.Config.GetDeviceInfo().GetEmail()).
			Msg("Reauthenticated with wrong account")
	} else {
		cli.Disconnect()
		cli.resetMissedEventsState(false)
		if err = cli.Client.Connect(bgCtx); err != nil {
			cli.resetMissedEventsState(true)
			zerolog.Ctx(ctx).Err(err).Msg("Failed to reconnect existing client after Google relogin")
		} else {
			err = gl.Override.Save(ctx)
			if err != nil {
				err = fmt.Errorf("failed to save cookies after relogin: %w", err)
			}
			return &bridgev2.LoginStep{
				Type:         bridgev2.LoginStepTypeComplete,
				StepID:       LoginStepIDComplete,
				Instructions: msgStepReauthInstructions.Message(),
				CompleteParams: &bridgev2.LoginCompleteParams{
					UserLoginID: gl.Override.ID,
					UserLogin:   gl.Override,
				},
			}, err
		}
	}
	meta.Session.SetCookies(nil)
	return nil, nil
}

func (gl *GoogleLoginProcess) SubmitCookies(ctx context.Context, cookies map[string]string) (*bridgev2.LoginStep, error) {
	botGuardToken, err := libgm.ParseBotGuardToken(cookies[loginFieldBotGuardToken])
	if clientErr, ok := errors.AsType[libgm.BotGuardClientError](err); ok {
		zerolog.Ctx(ctx).Warn().Str(zerolog.ErrorFieldName, clientErr.Message).
			Msg("Client failed to generate BotGuard token")
		return nil, ErrPairAttestationRequired.WithInternalError(err)
	} else if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to parse botguard token from login cookies")
		return nil, bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Failed to parse botguard token"))
	}
	if ad := gl.botGuardAuthData; ad != nil {
		if botGuardToken == nil {
			return nil, ErrPairAttestationRequired
		}
		botGuardToken.Token.IsRetry = gl.botGuardRetry
		gl.botGuardAuthData = nil
		return gl.submitWithAuthData(ctx, ad, false, botGuardToken)
	}
	if gl.canReauth && gl.Override != nil {
		success, err := gl.doOverrideLogin(ctx, cookies)
		if success != nil || err != nil {
			return success, err
		}
	}
	ad := libgm.NewAuthData()
	ad.Cookies = cookies
	return gl.submitWithAuthData(ctx, ad, false, botGuardToken)
}

func (gl *GoogleLoginProcess) submitWithAuthData(ctx context.Context, ad *libgm.AuthData, repair bool, botGuardToken *libgm.BotGuardToken) (*bridgev2.LoginStep, error) {
	if botGuardToken == nil && gl.Main.Config.RequireBotGuard && !repair {
		gl.botGuardAuthData = ad
		return botguardLoginStep(ad.Cookies), nil
	}
	gl.Client = libgm.NewClient(
		ad,
		nil,
		gl.User.Log.With().Str("component", "libgm").Str("parent_action", "google pair").Logger(),
		gl.Main.br.GetHTTPClientSettings(),
	)
	gl.Client.BrowserDetails = gl.Main.browserDetails
	gl.Client.SetEventHandler(func(evt any) {
		gl.Client.Logger.Warn().Type("event_type", evt).Msg("Unexpected pre-pairing event")
	})
	err := gl.Client.FetchConfig(ctx)
	if err != nil {
		if repair {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to fetch config to re-pair with existing cookies")
			return nil, nil
		}
		return nil, fmt.Errorf("%w: %w", ErrPairStartUnknown, err)
	} else if repair && gl.Client.Config.GetDeviceInfo().GetEmail() == "" {
		zerolog.Ctx(ctx).Debug().Msg("No email found in config, can't re-pair with existing cookies")
		return nil, nil
	}
	if botGuardToken == nil && gl.Main.Config.RequireBotGuard {
		gl.botGuardAuthData = ad
		return botguardLoginStep(ad.Cookies), nil
	}
	var emoji string
	bgCtx, cancel := context.WithCancel(gl.Client.Logger.WithContext(gl.Main.br.BackgroundCtx))
	gl.bgCancel = cancel
	emoji, gl.Sess, err = gl.Client.StartGaiaPairing(ctx, bgCtx, botGuardToken)
	if err != nil {
		gl.Client.Disconnect()
		var reqErr events.RequestError
		switch {
		case errors.Is(err, libgm.ErrNoDevicesFound):
			return nil, ErrPairNoDevices
		case errors.Is(err, libgm.ErrPhoneNotFound):
			return nil, ErrPairPhoneNotFound
		case errors.Is(err, libgm.ErrPhoneInactive):
			return nil, ErrPairPhoneInactive
		case errors.Is(err, libgm.ErrPairingInitTimeout):
			return nil, ErrPairPhoneNotResponding
		case errors.Is(err, events.ErrAttestationRequired):
			if botGuardToken == nil {
				cancel()
				gl.botGuardAuthData = ad
				gl.botGuardRetry = 1
				return botguardLoginStep(ad.Cookies), nil
			}
			return nil, ErrPairAttestationRequired
		case errors.Is(err, events.ErrCallerNoPermission):
			return nil, ErrPairCallerNoPermission
		case errors.As(err, &reqErr) && reqErr.Data != nil:
			return nil, fmt.Errorf("%w (%w)", ErrPairStartUnknown.AppendMessage(": unexpected Google error %d", reqErr.Data.Type), err)
		default:
			return nil, fmt.Errorf("%w: %w", ErrPairStartUnknown, err)
		}
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeDisplayAndWait,
		StepID:       LoginStepIDEmoji,
		Instructions: msgStepEmojiInstructions.Message(),
		DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{
			Type:     bridgev2.LoginDisplayTypeEmoji,
			Data:     emoji,
			ImageURL: libgm.GetEmojiSVG(emoji),
		},
	}, nil
}

func (gl *GoogleLoginProcess) Wait(ctx context.Context) (*bridgev2.LoginStep, error) {
	defer func() {
		if c := gl.bgCancel; c != nil {
			c()
		}
	}()
	phoneID, err := gl.Client.FinishGaiaPairing(ctx, gl.Sess)
	if err != nil {
		gl.Client.Disconnect()
		var reqErr events.RequestError
		switch {
		case errors.Is(err, libgm.ErrIncorrectEmoji):
			return nil, ErrPairIncorrectEmoji
		case errors.Is(err, libgm.ErrPairingCancelled):
			return nil, ErrPairCancelled
		case errors.Is(err, libgm.ErrPairingTimeout):
			return nil, ErrPairTimeout
		case errors.Is(err, libgm.ErrPairingSuperseded):
			return nil, ErrPairSuperseded
		case errors.Is(err, context.Canceled):
			// This should only happen if the client already disconnected, so clients will probably never see this error code.
			return nil, err
		case errors.As(err, &reqErr) && reqErr.Data != nil:
			return nil, fmt.Errorf("%w (%w)", ErrPairWaitUnknown.AppendMessage(": unexpected Google error %d", reqErr.Data.Type), err)
		default:
			return nil, fmt.Errorf("%w: %w", ErrPairWaitUnknown, err)
		}
	}
	deviceID, legacyID := "", ""
	if gl.Sess != nil {
		deviceID = gl.Sess.DestDeviceID
		legacyID = gl.Sess.LegacyPhoneID
	}
	email := gl.Client.AuthData.Mobile.GetSourceID()
	loginID := gl.resolveLoginID(phoneID, legacyID, email, deviceID, gl.Client.AuthData.DestPhoneID)
	return gl.Main.finishLogin(ctx, gl.User, gl.Client, false, loginID, email, deviceID)
}

func googleLoginEmail(ul *bridgev2.UserLogin) string {
	if ul == nil {
		return ""
	}
	email, _, _ := strings.Cut(string(ul.ID), "/")
	if !strings.Contains(email, "@") {
		return ""
	}
	return email
}

func (gl *GoogleLoginProcess) resolveLoginID(defaultID, legacyID, email, deviceID string, destPhoneID uint64) string {
	if email == "" {
		return defaultID
	}
	if gl.Override != nil && isSameGooglePhoneLogin(gl.Override, email, legacyID, deviceID, destPhoneID) {
		return string(gl.Override.ID)
	}
	for _, existing := range gl.User.GetUserLogins() {
		if isSameGooglePhoneLogin(existing, email, legacyID, deviceID, destPhoneID) {
			return string(existing.ID)
		}
	}
	return defaultID
}

func isSameGooglePhoneLogin(ul *bridgev2.UserLogin, email, legacyID, deviceID string, destPhoneID uint64) bool {
	if !strings.EqualFold(googleLoginEmail(ul), email) {
		return false
	}
	meta, ok := ul.Metadata.(*UserLoginMetadata)
	if !ok || meta == nil {
		return false
	}
	stored := meta.GetPhoneDeviceID()
	if deviceID != "" {
		if stored != "" {
			return strings.EqualFold(stored, deviceID)
		}
		return legacyID != "" && strings.EqualFold(string(ul.ID), legacyID)
	}
	return destPhoneID != 0 && meta.Session != nil && meta.Session.DestPhoneID == destPhoneID
}

func (gc *GMConnector) finishLogin(ctx context.Context, user *bridgev2.User, client *libgm.Client, qr bool, phoneID, remoteName, deviceID string) (*bridgev2.LoginStep, error) {
	client.Disconnect()
	loginID := networkid.UserLoginID(phoneID)
	var idPrefix string
	if gc.Config.DeterministicIDPrefix {
		idHash := sha256.Sum256([]byte(loginID))
		idPrefix = hex.EncodeToString(idHash[:8])
	} else {
		var err error
		idPrefix, err = gc.DB.GetLoginPrefix(ctx, loginID)
		if err != nil {
			return nil, fmt.Errorf("failed to get login prefix: %w", err)
		}
	}
	ul, err := user.NewLogin(ctx, &database.UserLogin{
		ID:         loginID,
		RemoteName: remoteName,
		Metadata: &UserLoginMetadata{
			Session:       client.AuthData,
			PhoneDeviceID: deviceID,
			IDPrefix:      idPrefix,
		},
	}, &bridgev2.NewLoginParams{
		DeleteOnConflict: true,
	})
	if err != nil {
		return nil, err
	}
	if qr {
		// Sleep for a bit to let the phone save the pair data. If we reconnect too quickly,
		// the phone won't recognize the session the bridge will get unpaired.
		time.Sleep(2 * time.Second)
	}
	ul.Client.Connect(ul.Log.WithContext(gc.br.BackgroundCtx))
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeComplete,
		StepID:       LoginStepIDComplete,
		Instructions: msgStepCompleteInstructions.Message(),
		CompleteParams: &bridgev2.LoginCompleteParams{
			UserLoginID: ul.ID,
			UserLogin:   ul,
		},
	}, nil
}
