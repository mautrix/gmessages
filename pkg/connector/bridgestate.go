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
	"maunium.net/go/mautrix/bridgev2/status"
)

const PhoneNotRespondingMessage = "Your Google Messages app is not responding. Open the Google Messages app on your phone, ensure messages send, and battery optimization is off. If needed, remove and re-add the connection."
const PhoneRejectedRelinkMessage = "Google Messages on your phone rejected the request, please re-link the connection"
const NoSIMMessage = "Google Messages on your phone isn't reporting a SIM card. If you moved your SIM to another phone, re-link the connection from that phone."
const NotDefaultSMSAppMessage = "Google Messages isn't set as the default SMS app on your phone, which can stop SMS and MMS from sending. Set Google Messages as the default SMS app, then try again."
const MMSTooLargeMessage = "This MMS didn't send. The attachment is probably too large for your carrier's MMS limit, so try a smaller file or send a link instead."
const RCSNotConnectedMessage = "RCS isn't connected on your phone. Open Google Messages on your phone, check Messages settings > RCS chats, and try again once it shows Connected."

const (
	GMListenError               status.BridgeStateErrorCode = "gm-listen-error"
	GMFatalError                status.BridgeStateErrorCode = "gm-listen-fatal-error"
	GMUnpaired                  status.BridgeStateErrorCode = "gm-unpaired"
	GMUnpaired404               status.BridgeStateErrorCode = "gm-unpaired-entity-not-found"
	GMUnpairedKeysRejected      status.BridgeStateErrorCode = "gm-unpaired-keys-rejected"
	GMUnpairedOtherPhone        status.BridgeStateErrorCode = "gm-unpaired-other-phone"
	GMLoggedOut401              status.BridgeStateErrorCode = "gm-logged-out-401-polling"
	GMLoggedOutWorkspaceSession status.BridgeStateErrorCode = "gm-logged-out-workspace-session"
	GMLoggedOutInvalidCreds     status.BridgeStateErrorCode = "gm-logged-out-invalid-credentials"
	GMUnpaired403               status.BridgeStateErrorCode = "gm-unpaired-permission-denied"
	GMLoggedOutNoEmailInConfig  status.BridgeStateErrorCode = "gm-logged-out-no-email-in-config"
	GMNotLoggedIn               status.BridgeStateErrorCode = "gm-not-logged-in"
	GMNotLoggedInCanReauth      status.BridgeStateErrorCode = "gm-not-logged-in-can-reauth"
	GMNotLoggedInCanRepair      status.BridgeStateErrorCode = "gm-not-logged-in-can-repair"
	GMConnecting                status.BridgeStateErrorCode = "gm-connecting"
	GMConnectionFailed          status.BridgeStateErrorCode = "gm-connection-failed"
	GMConfigFetchFailed         status.BridgeStateErrorCode = "gm-config-fetch-failed"
	GMPingFailed                status.BridgeStateErrorCode = "gm-ping-failed"
	GMNotDefaultSMSApp          status.BridgeStateErrorCode = "gm-not-default-sms-app"
	GMBrowserInactive           status.BridgeStateErrorCode = "gm-browser-inactive"
	GMBrowserInactiveTimeout    status.BridgeStateErrorCode = "gm-browser-inactive-timeout"
	GMBrowserInactiveInactivity status.BridgeStateErrorCode = "gm-browser-inactive-inactivity"
	GMPhoneNotResponding        status.BridgeStateErrorCode = "gm-phone-not-responding"
	GMSwitchedToGoogleLogin     status.BridgeStateErrorCode = "gm-switched-to-google-login"
	GMPairedPhoneGone           status.BridgeStateErrorCode = "gm-paired-phone-gone"
)

func init() {
	status.BridgeStateHumanErrors.Update(status.BridgeStateErrorMap{
		GMListenError:               "Error polling messages from Google Messages server, the bridge will try to reconnect",
		GMFatalError:                "Fatal error polling messages from Google Messages server",
		GMConfigFetchFailed:         "Failed to initialize connection to Google Messages",
		GMConnectionFailed:          "Failed to connect to Google Messages",
		GMPingFailed:                "Couldn't reach Google Messages, the bridge will keep retrying",
		GMNotLoggedIn:               "Unpaired from Google Messages, please re-link the connection to continue using SMS/RCS",
		GMNotLoggedInCanReauth:      "Unpaired from Google Messages, please re-link the connection to continue using SMS/RCS",
		GMNotLoggedInCanRepair:      "Unpaired from Google Messages, please re-link the connection to continue using SMS/RCS",
		GMUnpaired:                  "Unpaired from Google Messages, please re-link the connection to continue using SMS/RCS",
		GMUnpaired404:               "Unpaired from Google Messages, please re-link the connection to continue using SMS/RCS",
		GMUnpairedKeysRejected:      "Unpaired from Google Messages, please re-link the connection to continue using SMS/RCS",
		GMUnpairedOtherPhone:        "Unpaired from Google Messages. Google Messages is also set up on another phone with this Google account, which can disconnect this one every day. Open Google Messages on this phone, tap your profile picture > Device pairing > Pair with this phone again (or sign out of Google Messages on the other phone), then re-link the connection.",
		GMLoggedOut401:              "Unpaired from Google Messages, please re-link the connection to continue using SMS/RCS",
		GMLoggedOutWorkspaceSession: "Google signed this account out. If it's a Google Workspace account, Google signs it out of Google on the web every 14 days by default; on some Workspace plans the admin can change this in Google session control. Sign in again to reconnect.",
		GMLoggedOutInvalidCreds:     "Unpaired from Google Messages, please re-link the connection to continue using SMS/RCS",
		GMUnpaired403:               "Unpaired from Google Messages, please re-link the connection to continue using SMS/RCS",
		GMLoggedOutNoEmailInConfig:  "Unpaired from Google Messages, please re-link the connection to continue using SMS/RCS",
		GMNotDefaultSMSApp:          "Google Messages isn't set as the default SMS app. Please set the default SMS app on your Android phone to Google Messages to continue using SMS/RCS.",
		GMBrowserInactive:           "Google Messages opened in another browser",
		GMBrowserInactiveTimeout:    "Google Messages disconnected due to timeout",
		GMBrowserInactiveInactivity: "Google Messages disconnected due to inactivity",
		GMPhoneNotResponding:        PhoneNotRespondingMessage,
		GMSwitchedToGoogleLogin:     "You switched to Google account pairing, please log in to continue using SMS/RCS",
		GMPairedPhoneGone:           "Google Messages on your phone was reset or moved to another phone, please re-link the connection to continue using SMS/RCS",
	})
}

func (gc *GMClient) sendConnectedIfChanged() {
	state := status.BridgeState{StateEvent: status.StateConnected}
	prev := gc.UserLogin.BridgeState.GetPrevUnsent()
	if filled := state.Fill(gc.UserLogin); prev.ShouldDeduplicate(&filled) {
		return
	}
	gc.UserLogin.BridgeState.Send(state)
}

func (gc *GMClient) FillBridgeState(state status.BridgeState) status.BridgeState {
	if state.Info == nil {
		state.Info = make(map[string]any)
	}
	if state.StateEvent == status.StateConnected {
		state.Info["sims"] = gc.Meta.GetSIMsForBridgeState()
		state.Info["settings"] = gc.Meta.Settings
		state.Info["battery_low"] = gc.batteryLow
		state.Info["mobile_data"] = gc.mobileData
		state.Info["browser_active"] = gc.browserInactiveType == ""
		state.Info["google_account_pairing"] = gc.SwitchedToGoogleLogin
		if !gc.ready {
			state.StateEvent = status.StateConnecting
			state.Error = GMConnecting
		}
		if !gc.PhoneResponding {
			state.StateEvent = status.StateTransientDisconnect
			state.Error = GMPhoneNotResponding
			state.UserAction = status.UserActionOpenNative
		}
		if gc.SwitchedToGoogleLogin {
			state.StateEvent = status.StateBadCredentials
			state.Error = GMSwitchedToGoogleLogin
			state.UserAction = status.UserActionRelogin
		}
		if gc.longPollingError != nil {
			state.StateEvent = status.StateTransientDisconnect
			state.Error = GMListenError
			state.Info["go_error"] = gc.longPollingError.Error()
		}
		if gc.browserInactiveType != "" {
			if gc.Main.Config.AggressiveReconnect {
				state.StateEvent = status.StateTransientDisconnect
			} else {
				state.StateEvent = status.StateBadCredentials
			}
			state.Error = gc.browserInactiveType
		}
	}
	return state
}
