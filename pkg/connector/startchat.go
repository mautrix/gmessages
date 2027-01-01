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
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"go.mau.fi/util/shape"
	"google.golang.org/protobuf/proto"
	"maunium.net/go/mautrix"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

var (
	_ bridgev2.IdentifierResolvingNetworkAPI = (*GMClient)(nil)
	_ bridgev2.GroupCreatingNetworkAPI       = (*GMClient)(nil)
	_ bridgev2.ContactListingNetworkAPI      = (*GMClient)(nil)
	_ bridgev2.IdentifierValidatingNetwork   = (*GMConnector)(nil)
)

func isNumber(char rune) bool {
	return char >= '0' && char <= '9'
}

func isHexLetter(char rune) bool {
	return char >= 'a' && char <= 'f'
}

func (gc *GMConnector) ValidateUserID(id networkid.UserID) bool {
	p1, p2 := parseAnyID(string(id))
	if len(p1) == 0 || len(p2) == 0 {
		return false
	}
	for _, d := range p1 {
		if !isNumber(d) && (!gc.Config.DeterministicIDPrefix || !isHexLetter(d)) {
			return false
		}
	}
	for _, d := range p2 {
		if !isNumber(d) {
			return false
		}
	}
	return true
}

func (gc *GMClient) ResolveIdentifier(ctx context.Context, identifier string, createChat bool) (*bridgev2.ResolveIdentifierResponse, error) {
	log := zerolog.Ctx(ctx)

	var phone string
	netID := networkid.UserID(identifier)
	if gc.Main.ValidateUserID(netID) {
		ghost, err := gc.Main.br.GetExistingGhostByID(ctx, netID)
		if err != nil {
			return nil, fmt.Errorf("failed to get ghost by ID: %w", err)
		} else if ghost != nil {
			prefix, _ := parseAnyID(string(ghost.ID))
			if prefix != gc.Meta.IDPrefix {
				return nil, fmt.Errorf("%w: prefix mismatch", bridgev2.ErrResolveIdentifierTryNext)
			}
			phone, err = gc.getGhostPhone(ctx, netID, ghost)
			if err != nil {
				return nil, err
			}
			if !createChat {
				log.Debug().Str("ghost_id", string(ghost.ID)).Msg("Returning ghost identifier")
				return &bridgev2.ResolveIdentifierResponse{
					Ghost:  ghost,
					UserID: ghost.ID,
				}, nil
			}
		}
	}
	if phone == "" {
		var err error
		phone, err = bridgev2.CleanNonInternationalPhoneNumber(identifier)
		if err != nil {
			log.Debug().Str("input_identifier", identifier).Msg("Invalid phone number passed to ResolveIdentifier")
			return nil, bridgev2.WrapRespErrManual(err, mautrix.MInvalidParam.ErrCode, http.StatusBadRequest)
		}
	}
	if !createChat {
		// All phone numbers are probably reachable, just return a fake response
		log.Debug().Str("phone", phone).Msg("Returning fake phone number response")
		return &bridgev2.ResolveIdentifierResponse{
			UserID: networkid.UserID(phone),
		}, nil
	}
	resp, err := gc.Client.GetOrCreateConversation(ctx, &gmproto.GetOrCreateConversationRequest{
		Numbers: []*gmproto.ContactNumber{{
			// This should maybe sometimes be 7
			MysteriousInt: 2,
			Number:        phone,
			Number2:       phone,
		}},
	})
	if err != nil {
		return nil, wrapRespError(err)
	}
	if resp.GetConversation().GetConversationID() == "" {
		logEvt := log.Warn().
			Stringer("response_status", resp.GetStatus()).
			Ints32("set_fields", shape.ProtoFields(resp))
		if resp.Conversation != nil {
			logEvt.
				Ints32("conv_set_fields", shape.ProtoFields(resp.Conversation)).
				Ints32("conv_unknown_fields", shape.ProtoUnknownFields(resp.Conversation))
		}
		if unknown := resp.ProtoReflect().GetUnknown(); len(unknown) > 0 {
			logEvt.Str("unknown_shape", shape.Protowire(unknown))
		}
		logEvt.Msg("No conversation ID in start chat response")
		return nil, fmt.Errorf("%w: no conversation ID in response (status: %s)", ErrNoConversationInResponse, resp.GetStatus())
	}
	convCopy := proto.Clone(resp.Conversation).(*gmproto.Conversation)
	convCopy.LatestMessage = nil
	log.Debug().Any("conversation_data", convCopy).Msg("Got conversation data for DM")
	portalKey := gc.portalKeyForConv(resp.Conversation)
	portalInfo, err := gc.wrapChatInfo(ctx, resp.Conversation)
	if err != nil {
		return nil, fmt.Errorf("failed to wrap chat info: %w", err)
	}
	var otherUserID networkid.UserID
	var otherUserInfo *gmproto.Participant
	for _, member := range resp.Conversation.Participants {
		if member.IsMe || !member.IsVisible {
			continue
		}
		if otherUserID != "" {
			log.Warn().
				Str("portal_id", string(portalKey.ID)).
				Str("previous_other_user_id", string(otherUserID)).
				Str("new_other_user_id", string(gc.MakeUserID(member.GetID().GetParticipantID()))).
				Msg("Multiple visible participants in DM")
		}
		otherUserID = gc.MakeUserID(member.GetID().GetParticipantID())
		otherUserInfo = member
	}
	var ghost *bridgev2.Ghost
	var userInfo *bridgev2.UserInfo
	if otherUserID == "" {
		log.Warn().
			Str("portal_id", string(portalKey.ID)).
			Msg("No visible participants in DM")
	} else {
		ghost, err = gc.Main.br.GetGhostByID(ctx, otherUserID)
		if err != nil {
			return nil, fmt.Errorf("failed to get ghost: %w", err)
		}
		userInfo = gc.wrapParticipantInfo(ctx, ghost, otherUserInfo, &participantThumbnails{})
	}
	log.Debug().Str("other_user_id", string(otherUserID)).Str("portal_key", string(portalKey.ID)).Msg("Returning new chat response")
	return &bridgev2.ResolveIdentifierResponse{
		Ghost:    ghost,
		UserID:   otherUserID,
		UserInfo: userInfo,
		Chat: &bridgev2.CreateChatResponse{
			PortalKey:  portalKey,
			PortalInfo: portalInfo,
		},
	}, nil
}

var (
	ErrRCSGroupRequiresName = bridgev2.WrapRespErrManual(errors.New("RCS group creation requires a name"), "FI.MAU.GMESSAGES.RCS_REQUIRES_NAME", http.StatusBadRequest)
	ErrMinimumTwoUsers      = bridgev2.WrapRespErr(errors.New("need at least 2 users to create a group"), mautrix.MInvalidParam)

	ErrGhostPhoneUnknown        = bridgev2.RespError(mautrix.MInvalidParam.WithMessage("The contact's phone number isn't known, try using their phone number instead"))
	ErrNoConversationInResponse = bridgev2.RespError(mautrix.MUnknown.WithMessage("Google Messages couldn't start the chat"))
)

func (gc *GMClient) CreateGroup(ctx context.Context, params *bridgev2.GroupCreateParams) (*bridgev2.CreateChatResponse, error) {
	log := zerolog.Ctx(ctx)

	if len(params.Participants) < 2 {
		return nil, ErrMinimumTwoUsers
	}
	reqData := &gmproto.GetOrCreateConversationRequest{
		Numbers:      make([]*gmproto.ContactNumber, len(params.Participants)),
		RCSGroupName: ptr.NonZero(ptr.Val(params.Name).Name),
	}
	for i, user := range params.Participants {
		var phone string
		_, err := gc.ParseUserID(user)
		if err == nil {
			ghost, err := gc.Main.br.GetExistingGhostByID(ctx, user)
			if err != nil {
				return nil, fmt.Errorf("failed to get ghost %s: %w", user, err)
			}
			phone, err = gc.getGhostPhone(ctx, user, ghost)
			if err != nil {
				return nil, err
			}
		} else {
			// Hack to allow ResolveIdentifier results (raw phone numbers) here
			phone = string(user)
		}
		reqData.Numbers[i] = &gmproto.ContactNumber{
			MysteriousInt: 2,
			Number:        phone,
			Number2:       phone,
		}
	}
	resp, err := gc.Client.GetOrCreateConversation(ctx, reqData)
	if resp.GetStatus() == gmproto.GetOrCreateConversationResponse_CREATE_RCS {
		if reqData.RCSGroupName == nil {
			reqData.RCSGroupName = ptr.Ptr("")
		}
		reqData.CreateRCSGroup = ptr.Ptr(true)
		resp, err = gc.Client.GetOrCreateConversation(ctx, reqData)
	}
	if err != nil {
		return nil, wrapRespError(err)
	}
	if resp.Conversation == nil {
		logEvt := log.Warn().
			Stringer("response_status", resp.GetStatus()).
			Ints32("set_fields", shape.ProtoFields(resp))
		if unknown := resp.ProtoReflect().GetUnknown(); len(unknown) > 0 {
			logEvt.Str("unknown_shape", shape.Protowire(unknown))
		}
		logEvt.Msg("No conversation data in create group response?")
		if traceEvt := log.Trace(); traceEvt.Enabled() {
			rawProto, _ := proto.Marshal(resp)
			traceEvt.Str("raw_response", base64.StdEncoding.EncodeToString(rawProto)).
				Msg("Create group response without conversation data")
		}
		return nil, fmt.Errorf("%w: no conversation data in response (status: %s)", ErrNoConversationInResponse, resp.GetStatus())
	}
	convCopy := proto.Clone(resp.Conversation).(*gmproto.Conversation)
	convCopy.LatestMessage = nil
	log.Debug().Any("conversation_data", convCopy).Msg("Got conversation data for new group")
	if resp.GetConversation().GetConversationID() == "" {
		log.Warn().
			Stringer("response_status", resp.GetStatus()).
			Ints32("set_fields", shape.ProtoFields(resp)).
			Ints32("unknown_fields", shape.ProtoUnknownFields(resp)).
			Ints32("conv_set_fields", shape.ProtoFields(resp.GetConversation())).
			Ints32("conv_unknown_fields", shape.ProtoUnknownFields(resp.GetConversation())).
			Msg("No conversation ID in create group response")
		return nil, fmt.Errorf("%w: no conversation ID in response (status: %s)", ErrNoConversationInResponse, resp.GetStatus())
	}
	portalKey := gc.portalKeyForConv(resp.Conversation)
	portalInfo, err := gc.wrapChatInfo(ctx, resp.Conversation)
	if err != nil {
		return nil, fmt.Errorf("failed to wrap chat info: %w", err)
	}
	var portal *bridgev2.Portal
	if params.RoomID != "" {
		portal, err = gc.Main.br.GetPortalByKey(ctx, portalKey)
		if err != nil {
			return nil, fmt.Errorf("failed to get portal by key: %w", err)
		}
		err = portal.UpdateMatrixRoomID(ctx, params.RoomID, bridgev2.UpdateMatrixRoomIDParams{
			SyncDBMetadata: func() {
				portal.Name = ptr.Val(params.Name).Name
				portal.NameSet = true
			},
			OverwriteOldPortal: true,
			TombstoneOldRoom:   true,
			DeleteOldRoom:      true,
			ChatInfo:           portalInfo,
			ChatInfoSource:     gc.UserLogin,
		})
		if err != nil {
			return nil, err
		}
	}
	return &bridgev2.CreateChatResponse{
		PortalKey:  portalKey,
		PortalInfo: portalInfo,
		Portal:     portal,
	}, nil
}

const (
	contactCacheTTL     = 5 * time.Minute
	contactFetchTimeout = 2 * time.Minute
	maxContactPages     = 50
)

type contactFetch struct {
	done chan struct{}
	err  error
}

func (gc *GMClient) getOrFetchContacts(ctx context.Context, needMore func([]*gmproto.Contact) bool) ([]*gmproto.Contact, error) {
	refresh := true
	for {
		gc.contactsFetchLock.Lock()
		contacts := gc.cachedContacts
		refresh = refresh && time.Since(gc.contactsFetchedAt) >= contactCacheTTL
		more := !refresh && gc.contactsNextPage != "" && needMore != nil && needMore(contacts)
		if !gc.PhoneResponding || (!refresh && !more) {
			gc.contactsFetchLock.Unlock()
			return contacts, nil
		}
		fetch := gc.contactsFetch
		if fetch == nil {
			var pageToken string
			if !refresh {
				pageToken = gc.contactsNextPage
			}
			fetch = &contactFetch{done: make(chan struct{})}
			gc.contactsFetch = fetch
			go gc.runContactFetch(context.WithoutCancel(ctx), fetch, pageToken)
		}
		gc.contactsFetchLock.Unlock()
		select {
		case <-fetch.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if fetch.err != nil {
			gc.contactsFetchLock.Lock()
			contacts, fetchedAt := gc.cachedContacts, gc.contactsFetchedAt
			gc.contactsFetchLock.Unlock()
			if fetchedAt.IsZero() {
				return nil, fetch.err
			}
			return contacts, nil
		}
	}
}

func (gc *GMClient) runContactFetch(ctx context.Context, fetch *contactFetch, pageToken string) {
	ctx, cancel := context.WithTimeout(ctx, contactFetchTimeout)
	defer cancel()
	log := zerolog.Ctx(ctx)
	var resp *gmproto.ListContactsResponse
	if cli := gc.Client; cli == nil {
		fetch.err = libgm.ErrClientIsNil
	} else {
		resp, fetch.err = cli.ListContacts(ctx, pageToken)
	}
	gc.contactsFetchLock.Lock()
	defer gc.contactsFetchLock.Unlock()
	defer close(fetch.done)
	gc.contactsFetch = nil
	if fetch.err != nil {
		log.Warn().Err(fetch.err).Bool("first_page", pageToken == "").Msg("Failed to fetch contact list page")
		return
	}
	gc.contactsLock.Lock()
	defer gc.contactsLock.Unlock()
	if pageToken == "" {
		gc.cachedContacts = nil
		gc.contactsByNumber = make(map[string]*gmproto.Contact)
		gc.contactPageTokens = make(map[string]struct{})
		gc.contactsFetchedAt = time.Now()
	}
	gc.cachedContacts = append(gc.cachedContacts, resp.GetContacts()...)
	for _, contact := range resp.GetContacts() {
		if number := contact.GetNumber().GetNumber(); number != "" {
			gc.contactsByNumber[number] = contact
		}
	}
	nextPage := resp.GetNextPageToken()
	if _, seen := gc.contactPageTokens[nextPage]; nextPage != "" && (seen || len(gc.contactPageTokens)+1 >= maxContactPages) {
		log.Warn().Bool("repeated_token", seen).Int("pages", len(gc.contactPageTokens)+1).Msg("Stopping contact list paging")
		nextPage = ""
	} else if nextPage != "" {
		gc.contactPageTokens[nextPage] = struct{}{}
	}
	gc.contactsNextPage = nextPage
	log.Debug().
		Int("contact_count", len(gc.cachedContacts)).
		Bool("has_more", nextPage != "").
		Msg("Fetched contact list page")
}

func (gc *GMClient) lookupContactByNumber(ctx context.Context, phone string) *gmproto.Contact {
	gc.contactsLock.RLock()
	contact, ok := gc.contactsByNumber[phone]
	fetchedAt := gc.contactsFetchedAt
	gc.contactsLock.RUnlock()
	if ok {
		return contact
	}
	if fetchedAt.IsZero() {
		gc.refreshContactsInBackground(ctx)
	}
	return nil
}

func (gc *GMClient) refreshContactsInBackground(ctx context.Context) {
	if !gc.contactsRefreshing.CompareAndSwap(false, true) {
		return
	}
	log := zerolog.Ctx(ctx).With().Str("action", "refresh contact list").Logger()
	go func() {
		defer gc.contactsRefreshing.Store(false)
		if _, err := gc.getOrFetchContacts(log.WithContext(context.Background()), nil); err != nil {
			log.Warn().Err(err).Msg("Failed to refresh contact list")
		}
	}()
}

func (gc *GMClient) getGhostPhone(ctx context.Context, userID networkid.UserID, ghost *bridgev2.Ghost) (string, error) {
	if ghost != nil {
		if phone := ghost.Metadata.(*GhostMetadata).Phone; phone != "" {
			return phone, nil
		}
	}
	_, participantID := parseAnyID(string(userID))
	if participantID == "" {
		return "", fmt.Errorf("%w: phone number of ghost %s not known", ErrGhostPhoneUnknown, userID)
	}
	findPhone := func(contacts []*gmproto.Contact) string {
		for _, contact := range contacts {
			if contact.GetParticipantID() == participantID {
				if phone := contact.GetNumber().GetNumber(); phone != "" {
					return phone
				}
			}
		}
		return ""
	}
	contacts, err := gc.getOrFetchContacts(ctx, func(contacts []*gmproto.Contact) bool {
		return findPhone(contacts) == ""
	})
	if err != nil {
		return "", wrapRespError(err)
	} else if phone := findPhone(contacts); phone != "" {
		return phone, nil
	}
	return "", fmt.Errorf("%w: phone number of ghost %s not known", ErrGhostPhoneUnknown, userID)
}

func (gc *GMClient) GetContactList(ctx context.Context) ([]*bridgev2.ResolveIdentifierResponse, error) {
	contacts, err := gc.getOrFetchContacts(ctx, func([]*gmproto.Contact) bool { return true })
	if err != nil {
		return nil, wrapRespError(err)
	}
	resp := make([]*bridgev2.ResolveIdentifierResponse, len(contacts))
	for i, contact := range contacts {
		userID := gc.MakeUserID(contact.GetParticipantID())
		ghost, err := gc.Main.br.GetGhostByID(ctx, userID)
		if err != nil {
			return nil, fmt.Errorf("failed to get ghost %s: %w", userID, err)
		}
		resp[i] = &bridgev2.ResolveIdentifierResponse{
			Ghost:    ghost,
			UserID:   userID,
			UserInfo: gc.wrapContactInfo(ctx, ghost, contact, &participantThumbnails{}),
		}
	}
	return resp, nil
}
