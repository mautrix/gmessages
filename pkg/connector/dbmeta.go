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
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"go.mau.fi/util/exerrors"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/random"
	"golang.org/x/exp/maps"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

func (gc *GMConnector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		Portal: func() any {
			return &PortalMetadata{}
		},
		Ghost: func() any {
			return &GhostMetadata{}
		},
		Message: func() any {
			return &MessageMetadata{}
		},
		Reaction: nil,
		UserLogin: func() any {
			return &UserLoginMetadata{}
		},
	}
}

type PortalMetadata struct {
	Type     gmproto.ConversationType     `json:"type"`
	SendMode gmproto.ConversationSendMode `json:"send_mode"`
	ForceRCS bool                         `json:"force_rcs"`

	OutgoingID     string `json:"outgoing_id"`
	LegacyStableID string `json:"stable_id,omitempty"`

	MarkedUnreadTS int64 `json:"marked_unread_ts,omitempty"`
}

type GhostMetadata struct {
	Phone          string             `json:"phone,omitempty"`
	ContactID      string             `json:"contact_id,omitempty"`
	AvatarUpdateTS jsontime.UnixMilli `json:"avatar_update_ts,omitzero"`
	HasName        bool               `json:"has_name,omitempty"`
}

type MessageMetadata struct {
	Type        gmproto.MessageStatusType `json:"type,omitempty"`
	MessageType int64                     `json:"message_type,omitempty"`

	GlobalMediaStatus string   `json:"media_status,omitempty"`
	GlobalPartCount   int      `json:"part_count,omitempty"`
	GlobalStatusText  string   `json:"status_text,omitempty"`
	GroupReadBy       []string `json:"group_receipt_sent,omitempty"`
	HasLinkPreview    bool     `json:"has_link_preview,omitempty"`

	TextHash         string `json:"text_hash,omitempty"`
	MediaPartID      string `json:"media_part_id,omitempty"`
	MediaID          string `json:"media_id,omitempty"`
	MediaKey         []byte `json:"media_key,omitempty"`
	MediaMIME        string `json:"media_mime,omitempty"`
	MediaPending     bool   `json:"media_pending,omitempty"`
	MediaFailed      bool   `json:"media_failed,omitempty"`
	MediaIsThumbnail bool   `json:"media_is_thumbnail,omitempty"`
	// All media IDs the part has had, as direct media URIs embed a hash of the original one.
	MediaIDs []string `json:"media_ids,omitempty"`

	IsOutgoing      bool `json:"is_outgoing,omitempty"`
	MSSSent         bool `json:"mss_sent,omitempty"`
	MSSFailSent     bool `json:"mss_fail_sent,omitempty"`
	MSSDeliverySent bool `json:"mss_delivery_sent,omitempty"`
	ReadReceiptSent bool `json:"read_receipt_sent,omitempty"`

	OrigMXID id.EventID `json:"orig_mxid,omitempty"`
}

func (m *MessageMetadata) GetOrigMXID(mxid id.EventID) id.EventID {
	if m.OrigMXID != "" {
		return m.OrigMXID
	}
	return mxid
}

func (m *MessageMetadata) IsSMSOrMMS() bool {
	switch m.MessageType {
	case 1, 2, 3:
		return true
	default:
		return false
	}
}

type UserLoginMetadata struct {
	lock               sync.RWMutex
	Session            *libgm.AuthData             `json:"session"`
	SelfParticipantIDs []string                    `json:"self_participant_ids"`
	SIMMetadata        map[string]*gmproto.SIMCard `json:"sim_metadata"`
	Settings           UserSettings                `json:"settings"`
	PhoneCheckedAt     jsontime.Unix               `json:"phone_checked_at,omitzero"`
	PhoneDeviceID      string                      `json:"phone_device_id,omitempty"`
	IDPrefix           string                      `json:"id_prefix"`
	PushKeys           *PushKeys                   `json:"push_keys"`
	LoggedInAt         jsontime.Unix               `json:"logged_in_at,omitzero"`

	ChatListSynced bool `json:"chat_list_synced,omitempty"`
}

type PushKeys struct {
	Token   string `json:"token"`
	P256DH  []byte `json:"p256dh"`
	Auth    []byte `json:"auth"`
	Private []byte `json:"private"`
}

func (ulm *UserLoginMetadata) GeneratePushKeys() {
	privateKey := exerrors.Must(ecdh.P256().GenerateKey(rand.Reader))
	ulm.PushKeys = &PushKeys{
		P256DH:  privateKey.Public().(*ecdh.PublicKey).Bytes(),
		Auth:    random.Bytes(16),
		Private: privateKey.Bytes(),
	}
}

type UserSettings struct {
	SettingsReceived    bool `json:"settings_received"`
	RCSEnabled          bool `json:"rcs_enabled"`
	ReadReceipts        bool `json:"read_receipts"`
	TypingNotifications bool `json:"typing_notifications"`

	// Not always provided, we apply them when set
	IsDefaultSMSApp   *bool `json:"is_default_sms_app,omitempty"`
	PushNotifications *bool `json:"push_notifications,omitempty"`
}

func (us UserSettings) Equal(other UserSettings) bool {
	var boolPtrEqual = func(a, b *bool) bool {
		if a == nil || b == nil {
			return a == b
		}
		return *a == *b
	}
	return us.SettingsReceived == other.SettingsReceived &&
		us.RCSEnabled == other.RCSEnabled &&
		us.ReadReceipts == other.ReadReceipts &&
		us.TypingNotifications == other.TypingNotifications &&
		boolPtrEqual(us.IsDefaultSMSApp, other.IsDefaultSMSApp) &&
		boolPtrEqual(us.PushNotifications, other.PushNotifications)
}

type bridgeStateSIMMeta struct {
	CarrierName   string `json:"carrier_name"`
	ColorHex      string `json:"color_hex"`
	ParticipantID string `json:"participant_id"`
	RCSEnabled    bool   `json:"rcs_enabled"`
	PhoneNumber   string `json:"phone_number"`
}

type serializableUserLoginMetadata UserLoginMetadata

func (ulm *UserLoginMetadata) CopyFrom(other any) {
	otherULM, ok := other.(*UserLoginMetadata)
	if !ok || otherULM == nil {
		panic(fmt.Errorf("invalid type %T provided to UserLoginMetadata.CopyFrom", other))
	}
	if otherULM == ulm {
		return
	}
	ulm.lock.Lock()
	defer ulm.lock.Unlock()
	ulm.Session = otherULM.Session
	if otherULM.PhoneDeviceID != "" {
		ulm.PhoneDeviceID = otherULM.PhoneDeviceID
	}
	ulm.ChatListSynced = otherULM.ChatListSynced
}

func (ulm *UserLoginMetadata) GetPhoneDeviceID() string {
	ulm.lock.RLock()
	defer ulm.lock.RUnlock()
	return ulm.PhoneDeviceID
}

func (ulm *UserLoginMetadata) SetPhoneDeviceID(id string) bool {
	id = strings.ToLower(id)
	if id == "" {
		return false
	}
	ulm.lock.Lock()
	defer ulm.lock.Unlock()
	if ulm.PhoneDeviceID == id {
		return false
	}
	ulm.PhoneDeviceID = id
	return true
}

func (ulm *UserLoginMetadata) MarshalJSON() ([]byte, error) {
	ulm.lock.RLock()
	defer ulm.lock.RUnlock()
	return json.Marshal((*serializableUserLoginMetadata)(ulm))
}

func (ulm *UserLoginMetadata) UnmarshalJSON(data []byte) error {
	ulm.lock.Lock()
	defer ulm.lock.Unlock()
	ulm.clearUnlocked()
	return json.Unmarshal(data, (*serializableUserLoginMetadata)(ulm))
}

func (ulm *UserLoginMetadata) clearUnlocked() {
	ulm.Session = nil
	ulm.SelfParticipantIDs = nil
	ulm.SIMMetadata = nil
	ulm.Settings = UserSettings{}
	ulm.PhoneDeviceID = ""
	ulm.IDPrefix = ""
	ulm.PushKeys = nil
	ulm.ChatListSynced = false
	ulm.LoggedInAt = jsontime.Unix{}
}

func (ulm *UserLoginMetadata) AddSelfParticipantID(id string) bool {
	if id == "" {
		return false
	}
	ulm.lock.Lock()
	defer ulm.lock.Unlock()
	if !slices.Contains(ulm.SelfParticipantIDs, id) {
		ulm.SelfParticipantIDs = append(ulm.SelfParticipantIDs, id)
		return true
	}
	return false
}

func (ulm *UserLoginMetadata) IsSelfParticipantID(id string) bool {
	ulm.lock.RLock()
	defer ulm.lock.RUnlock()
	return slices.Contains(ulm.SelfParticipantIDs, id)
}

func (ulm *UserLoginMetadata) IsChatListSynced() bool {
	ulm.lock.RLock()
	defer ulm.lock.RUnlock()
	return ulm.ChatListSynced
}

func (ulm *UserLoginMetadata) MarkChatListSynced(ctx context.Context) bool {
	ulm.lock.Lock()
	defer ulm.lock.Unlock()
	if ctx.Err() != nil {
		return false
	}
	ulm.ChatListSynced = true
	return true
}

func (ulm *UserLoginMetadata) SIMCount() int {
	ulm.lock.RLock()
	defer ulm.lock.RUnlock()
	return len(ulm.SIMMetadata)
}

func (ulm *UserLoginMetadata) GetSIMsForBridgeState() []bridgeStateSIMMeta {
	ulm.lock.RLock()
	defer ulm.lock.RUnlock()
	data := make([]bridgeStateSIMMeta, 0, len(ulm.SIMMetadata))
	for _, sim := range ulm.SIMMetadata {
		data = append(data, bridgeStateSIMMeta{
			CarrierName:   sim.GetSIMData().GetCarrierName(),
			ColorHex:      sim.GetSIMData().GetColorHex(),
			ParticipantID: sim.GetSIMParticipant().GetID(),
			RCSEnabled:    sim.GetRCSChats().GetEnabled(),
			PhoneNumber:   sim.GetSIMData().GetFormattedPhoneNumber(),
		})
	}
	slices.SortFunc(data, func(a, b bridgeStateSIMMeta) int {
		return strings.Compare(a.ParticipantID, b.ParticipantID)
	})
	return data
}

func (ulm *UserLoginMetadata) GetSIMs() []*gmproto.SIMCard {
	ulm.lock.RLock()
	defer ulm.lock.RUnlock()
	return maps.Values(ulm.SIMMetadata)
}

func (ulm *UserLoginMetadata) GetSIM(participantID string) *gmproto.SIMCard {
	ulm.lock.Lock()
	defer ulm.lock.Unlock()
	return ulm.SIMMetadata[participantID]
}

func (ulm *UserLoginMetadata) SetSIMs(sims []*gmproto.SIMCard) bool {
	ulm.lock.Lock()
	defer ulm.lock.Unlock()
	newMap := make(map[string]*gmproto.SIMCard)
	participantIDsChanged := false
	for _, sim := range sims {
		participantID := sim.GetSIMParticipant().GetID()
		newMap[sim.GetSIMParticipant().GetID()] = sim
		if !slices.Contains(ulm.SelfParticipantIDs, participantID) {
			ulm.SelfParticipantIDs = append(ulm.SelfParticipantIDs, participantID)
			participantIDsChanged = true
		}
	}
	oldMap := ulm.SIMMetadata
	ulm.SIMMetadata = newMap
	if participantIDsChanged || len(newMap) != len(oldMap) {
		return true
	}
	for participantID, sim := range newMap {
		existing, ok := oldMap[participantID]
		if !ok || !simsAreEqualish(existing, sim) {
			return true
		}
	}
	return false
}

func (ulm *UserLoginMetadata) PublicPushKeys() *libgm.PushKeys {
	if ulm == nil || ulm.PushKeys == nil {
		return nil
	}
	return &libgm.PushKeys{
		URL:    ulm.PushKeys.Token,
		P256DH: ulm.PushKeys.P256DH,
		Auth:   ulm.PushKeys.Auth,
	}
}

func simsAreEqualish(a, b *gmproto.SIMCard) bool {
	return a.GetRCSChats().GetEnabled() == b.GetRCSChats().GetEnabled() &&
		a.GetSIMData().GetCarrierName() == b.GetSIMData().GetCarrierName() &&
		a.GetSIMData().GetSIMPayload().GetSIMNumber() == b.GetSIMData().GetSIMPayload().GetSIMNumber() &&
		a.GetSIMData().GetSIMPayload().GetTwo() == b.GetSIMData().GetSIMPayload().GetTwo()
}
