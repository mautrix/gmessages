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
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exmaps"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/ptr"
	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

var _ bridgev2.PortalBridgeInfoFillingNetwork = (*GMConnector)(nil)

func (gc *GMConnector) FillPortalBridgeInfo(portal *bridgev2.Portal, content *event.BridgeEventContent) {
	switch portal.Metadata.(*PortalMetadata).Type {
	case gmproto.ConversationType_SMS:
		content.Protocol.ID = "gmessages-sms"
		content.Protocol.DisplayName = "Google Messages (SMS)"
	case gmproto.ConversationType_RCS:
		content.Protocol.ID = "gmessages-rcs"
		content.Protocol.DisplayName = "Google Messages (RCS)"
	}
}

type chatInfoError struct {
	err error
	at  time.Time
}

const chatInfoErrorMaxAge = 30 * time.Second

func (gc *GMClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	conversationID, err := gc.conversationIDForPortal(ctx, portal)
	if err != nil {
		return nil, err
	}
	if prevErr, ok := gc.chatInfoErrors.Pop(conversationID); ok && time.Since(prevErr.at) < chatInfoErrorMaxAge {
		return nil, prevErr.err
	}
	zerolog.Ctx(ctx).Info().Str("conversation_id", conversationID).Msg("Manually fetching chat info")
	conv, err := gc.Client.GetConversation(ctx, conversationID)
	if err != nil {
		return nil, err
	} else if conv == nil {
		return nil, fmt.Errorf("conversation not found")
	}
	gc.chatInfoCache.Set(conversationID, conv)
	switch conv.GetStatus() {
	case gmproto.ConversationStatus_SPAM_FOLDER, gmproto.ConversationStatus_DELETED, gmproto.ConversationStatus_TRASH_FOLDER:
		return nil, fmt.Errorf("conversation is in a blocked status: %s", conv.GetStatus())
	}
	return gc.wrapChatInfo(ctx, conv)
}

func (gc *GMClient) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	return nil, nil
}

func getOtherUserPhone(conv *gmproto.Conversation) string {
	if conv.IsGroupChat {
		return ""
	}
	nonSelfNumbers := make(exmaps.Set[string])
	for _, pcp := range conv.Participants {
		if pcp.IsMe || !pcp.IsVisible || pcp.ID.Number == "" {
			continue
		}
		nonSelfNumbers.Add(normalizeIdentifier(pcp.ID))
	}
	if len(nonSelfNumbers) != 1 {
		return ""
	}
	return nonSelfNumbers.AsList()[0]
}

func (gc *GMClient) wrapChatInfo(ctx context.Context, conv *gmproto.Conversation) (*bridgev2.ChatInfo, error) {
	log := zerolog.Ctx(ctx)
	roomType := database.RoomTypeDefault
	if !conv.IsGroupChat {
		roomType = database.RoomTypeDM
	}
	var name *string
	if conv.IsGroupChat {
		name = &conv.Name
	} else {
		name = bridgev2.DefaultChatName
	}
	userLoginChanged := false
	eventsDefaultPL := 0
	if conv.ReadOnly {
		eventsDefaultPL = 50
	}
	members := &bridgev2.ChatMemberList{
		IsFull: true,
		MemberMap: map[networkid.UserID]bridgev2.ChatMember{
			"": {EventSender: bridgev2.EventSender{IsFromMe: true}},
		},
		PowerLevels: &bridgev2.PowerLevelOverrides{
			Events: map[event.Type]int{
				event.StateRoomName:    0,
				event.StateRoomAvatar:  0,
				event.EventReaction:    eventsDefaultPL,
				event.EventRedaction:   0,
				event.BeeperDeleteChat: 0,
				event.BeeperBlockUser:  0,
			},
			UsersDefault:  ptr.Ptr(0),
			EventsDefault: ptr.Ptr(eventsDefaultPL),
			StateDefault:  ptr.Ptr(99),
			Invite:        ptr.Ptr(99),
			Kick:          ptr.Ptr(99),
			Ban:           ptr.Ptr(99),
			Redact:        ptr.Ptr(0),
		},
	}
	if conv.IsGroupChat && conv.Type == gmproto.ConversationType_RCS {
		self := members.MemberMap[""]
		self.PowerLevel = ptr.Ptr(75)
		members.MemberMap[""] = self
		members.PowerLevels.Invite = ptr.Ptr(50)
		members.PowerLevels.Kick = ptr.Ptr(50)
	}
	hasSelf := false
	nonSelfNumbers := make(exmaps.Set[string])
	thumbs := &participantThumbnails{}
	for _, pcp := range conv.Participants {
		if pcp.IsMe {
			hasSelf = true
			if gc.Meta.AddSelfParticipantID(pcp.ID.ParticipantID) {
				log.Debug().Any("participant", pcp).Msg("Added conversation participant to self participant IDs")
				userLoginChanged = true
			}
		} else if !pcp.IsVisible {
			log.Debug().Any("participant", pcp).Msg("Ignoring fake participant")
		} else if pcp.ID.Number == "" {
			logEvt := log.Warn().Any("participant", pcp)
			if unknown := shape.ProtoUnknownFields(pcp); len(unknown) > 0 {
				logEvt.Ints32("unknown_fields", unknown)
			}
			if unknown := shape.ProtoUnknownFields(pcp.GetID()); len(unknown) > 0 {
				logEvt.Ints32("id_unknown_fields", unknown)
			}
			logEvt.Msg("No number found in non-self participant entry")
		} else {
			userID := gc.MakeUserID(pcp.ID.ParticipantID)
			ghost, err := gc.Main.br.GetGhostByID(ctx, userID)
			if err != nil {
				return nil, err
			}
			nonSelfNumbers.Add(normalizeIdentifier(pcp.ID))
			members.MemberMap[userID] = bridgev2.ChatMember{
				EventSender: bridgev2.EventSender{Sender: gc.MakeUserID(pcp.ID.ParticipantID)},
				UserInfo:    gc.wrapParticipantInfo(ctx, ghost, pcp, thumbs),
				PowerLevel:  ptr.Ptr(50),
			}
		}
	}
	if roomType == database.RoomTypeDM && len(members.MemberMap) == 1 {
		return nil, fmt.Errorf("no other members found in DM conversation %s", conv.ConversationID)
	}
	// Override read-only flag for group chats to avoid race conditions. When created, groups are
	// initially read-only and turn writable very quickly. They're not read-only in any other case
	// except when leaving groups, so if we're in the group, treat it as writable.
	if conv.ReadOnly && conv.IsGroupChat && hasSelf {
		members.PowerLevels.Events[event.EventReaction] = 0
		members.PowerLevels.EventsDefault = ptr.Ptr(0)
	} else if conv.ReadOnly && conv.IsGroupChat {
		self := members.MemberMap[""]
		self.PowerLevel = ptr.Ptr(0)
		members.MemberMap[""] = self
	}
	if userLoginChanged {
		err := gc.UserLogin.Save(ctx)
		if err != nil {
			log.Warn().Msg("Failed to save user login")
		}
	}
	var tag event.RoomTag
	if conv.Pinned {
		tag = event.RoomTagFavourite
	} else if conv.Status == gmproto.ConversationStatus_ARCHIVED || conv.Status == gmproto.ConversationStatus_KEEP_ARCHIVED {
		tag = event.RoomTagLowPriority
	}
	var avatar *bridgev2.Avatar
	if conv.GroupAvatarURL != "" {
		avatar = gc.makeGroupAvatarFromURL(conv.GroupAvatarURL)
	}
	return &bridgev2.ChatInfo{
		Name:        name,
		UserBlocked: ptr.Ptr(conv.Status == gmproto.ConversationStatus_BLOCKED_FOLDER),
		Members:     members,
		Type:        &roomType,
		Avatar:      avatar,
		UserLocal: &bridgev2.UserLocalPortalInfo{
			Tag: &tag,
		},
		CanBackfill: true,
		ExtraUpdates: func(ctx context.Context, portal *bridgev2.Portal) (changed bool) {
			meta := portal.Metadata.(*PortalMetadata)
			if meta.Type != conv.Type {
				meta.Type = conv.Type
				changed = true
			}
			if meta.SendMode != conv.SendMode {
				meta.SendMode = conv.SendMode
				changed = true
			}
			if meta.OutgoingID != conv.DefaultOutgoingID {
				meta.OutgoingID = conv.DefaultOutgoingID
				changed = true
			}
			if meta.LegacyStableID != "" {
				meta.LegacyStableID = ""
				changed = true
			}
			return
		},
	}, nil
}

func (gc *GMClient) makeGroupAvatarFromURL(url string) *bridgev2.Avatar {
	avatarID := networkid.AvatarID(url)
	return &bridgev2.Avatar{
		ID: avatarID,
		Get: func(ctx context.Context) ([]byte, error) {
			return gc.Client.DownloadAvatar(ctx, url)
		},
	}
}

const MinAvatarUpdateInterval = 7 * 24 * time.Hour
const avatarFetchTimeoutCooldown = 10 * time.Minute

type participantThumbnails struct {
	ids  []string
	once sync.Once
	data map[string][]byte
	err  error
}

func (gc *GMClient) shouldUpdateGhostAvatar(meta *GhostMetadata, contactID, phone string) bool {
	if !gc.PhoneResponding {
		return false
	} else if meta.ContactID == contactID && time.Since(meta.AvatarUpdateTS.Time) < MinAvatarUpdateInterval {
		return false
	} else if time.Since(time.Unix(0, gc.avatarFetchTimedOutAt.Load())) < avatarFetchTimeoutCooldown {
		return false
	}
	return contactID != "" || phoneNumberMightHaveAvatar(phone)
}

func (gc *GMClient) getParticipantThumbnails(ctx context.Context, thumbs *participantThumbnails) (map[string][]byte, error) {
	thumbs.once.Do(func() {
		resp, err := gc.Client.GetParticipantThumbnail(ctx, thumbs.ids...)
		if errors.Is(err, libgm.ErrPhoneNotResponding) || errors.Is(err, libgm.ErrResponseWasAccountChange) {
			gc.avatarFetchTimedOutAt.Store(time.Now().UnixNano())
		}
		if err != nil {
			thumbs.err = fmt.Errorf("failed to get participant thumbnails: %w", err)
			return
		}
		zerolog.Ctx(ctx).Debug().
			Int("requested_count", len(thumbs.ids)).
			Int("returned_count", len(resp.GetThumbnail())).
			Msg("Fetched participant thumbnails")
		thumbs.data = make(map[string][]byte, len(resp.GetThumbnail()))
		for _, thumb := range resp.GetThumbnail() {
			thumbs.data[thumb.GetIdentifier()] = thumb.GetData().GetImageBuffer()
		}
	})
	return thumbs.data, thumbs.err
}

func (gc *GMClient) updateGhostAvatar(ctx context.Context, ghost *bridgev2.Ghost, participantID string, thumbs *participantThumbnails) (bool, error) {
	thumbnails, err := gc.getParticipantThumbnails(ctx, thumbs)
	if err != nil {
		return false, err
	}
	data, ok := thumbnails[participantID]
	if !ok && len(thumbs.ids) > 1 {
		zerolog.Ctx(ctx).Debug().
			Str("participant_id", participantID).
			Msg("Participant missing from batched thumbnail response, fetching it separately")
		thumbnails, err = gc.getParticipantThumbnails(ctx, &participantThumbnails{ids: []string{participantID}})
		if err != nil {
			return false, err
		}
		data = thumbnails[participantID]
	}
	ghost.Metadata.(*GhostMetadata).AvatarUpdateTS = jsontime.UnixMilliNow()
	if len(data) == 0 {
		ghost.UpdateAvatar(ctx, &bridgev2.Avatar{Remove: true})
	} else {
		ghost.UpdateAvatar(ctx, &bridgev2.Avatar{
			ID: networkid.AvatarID(fmt.Sprintf("hash:%x", sha256.Sum256(data))),
			Get: func(ctx context.Context) ([]byte, error) {
				return data, nil
			},
		})
	}
	return true, nil
}

const GeminiPhoneNumber = "+18339913448"

func phoneNumberMightHaveAvatar(phone string) bool {
	return strings.HasSuffix(phone, ".goog") || phone == GeminiPhoneNumber
}

func (gc *GMClient) wrapParticipantInfo(ctx context.Context, ghost *bridgev2.Ghost, contact *gmproto.Participant, thumbs *participantThumbnails) *bridgev2.UserInfo {
	return gc.makeUserInfo(
		ctx,
		ghost,
		thumbs,
		contact.GetID().GetNumber(),
		contact.GetFormattedNumber(),
		contact.GetContactID(),
		contact.GetFullName(),
		contact.GetFirstName(),
	)
}

func (gc *GMClient) wrapContactInfo(ctx context.Context, ghost *bridgev2.Ghost, contact *gmproto.Contact, thumbs *participantThumbnails) *bridgev2.UserInfo {
	return gc.makeUserInfo(
		ctx,
		ghost,
		thumbs,
		contact.GetNumber().GetNumber(),
		contact.GetNumber().GetFormattedNumber(),
		contact.GetContactID(),
		contact.GetName(),
		"",
	)
}

func (gc *GMClient) inheritNameByPhone(ctx context.Context, phone string) string {
	ghosts, err := gc.Main.br.DB.Ghost.GetByMetadata(ctx, "phone", phone)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Str("phone", phone).Msg("Failed to look up ghosts by phone number")
		return ""
	}
	for _, ghost := range ghosts {
		meta, ok := ghost.Metadata.(*GhostMetadata)
		if !ok || !meta.HasName || ghost.Name == "" {
			continue
		}
		// The bridge database is shared between logins, so only consider our own ghosts.
		if prefix, _ := parseAnyID(string(ghost.ID)); prefix != gc.Meta.IDPrefix {
			continue
		}
		return ghost.Name
	}
	return ""
}

func (gc *GMClient) makeUserInfo(ctx context.Context, ghost *bridgev2.Ghost, thumbs *participantThumbnails, phone, formattedNumber, contactID, fullName, firstName string) *bridgev2.UserInfo {
	var identifiers []string
	if phone != "" {
		identifiers = append(identifiers, fmt.Sprintf("tel:%s", phone))
	}
	meta := ghost.Metadata.(*GhostMetadata)
	hasName := fullName != "" || firstName != ""
	if !hasName && !meta.HasName && phone != "" {
		var source string
		if contact := gc.lookupContactByNumber(ctx, phone); contact.GetName() != "" {
			fullName = contact.GetName()
			contactID = contact.GetContactID()
			hasName, source = true, "contact list"
		} else if inherited := gc.inheritNameByPhone(ctx, phone); inherited != "" {
			fullName = inherited
			hasName, source = true, "previous ghost"
		}
		if hasName {
			zerolog.Ctx(ctx).Debug().
				Str("phone", phone).
				Str("name_source", source).
				Msg("Resolved name for participant that arrived without one")
		}
	}
	name := ptr.Ptr(gc.Main.Config.FormatDisplayname(formattedNumber, fullName, firstName))
	if !hasName && meta.HasName {
		name = nil
	}
	participantID, err := gc.ParseUserID(ghost.ID)
	avatarDue := err == nil && gc.shouldUpdateGhostAvatar(meta, contactID, phone)
	if avatarDue && !slices.Contains(thumbs.ids, participantID) {
		thumbs.ids = append(thumbs.ids, participantID)
	}
	return &bridgev2.UserInfo{
		Identifiers: identifiers,
		Name:        name,
		IsBot:       ptr.Ptr(false),
		ExtraUpdates: func(ctx context.Context, ghost *bridgev2.Ghost) (changed bool) {
			meta := ghost.Metadata.(*GhostMetadata)
			avatarDue := avatarDue && gc.shouldUpdateGhostAvatar(meta, contactID, phone)
			if meta.ContactID != contactID {
				changed = true
				meta.ContactID = contactID
				// The contact changed, so the avatar may have too: clear the update
				// timestamp to bypass the refresh backoff below.
				meta.AvatarUpdateTS = jsontime.UnixMilli{}
			}
			if hasName && !meta.HasName {
				changed = true
				meta.HasName = true
			}
			if meta.Phone != phone {
				changed = true
				meta.Phone = phone
			}
			if avatarDue {
				avatarChanged, err := gc.updateGhostAvatar(ctx, ghost, participantID, thumbs)
				if err != nil {
					zerolog.Ctx(ctx).Err(err).Msg("Failed to update ghost avatar")
				}
				changed = changed || avatarChanged
			}
			return
		},
	}
}
