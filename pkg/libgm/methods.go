package libgm

import (
	"context"
	"time"

	"go.mau.fi/util/ptr"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

func (c *Client) ListConversations(ctx context.Context, req *gmproto.ListConversationsRequest) (*gmproto.ListConversationsResponse, error) {
	if c == nil {
		return nil, ErrClientIsNil
	}
	msgType := gmproto.MessageType_BUGLE_MESSAGE
	if !c.conversationsFetchedOnce {
		msgType = gmproto.MessageType_BUGLE_ANNOTATION
		c.conversationsFetchedOnce = true
	}
	return typedResponse[*gmproto.ListConversationsResponse](c.getSessionHandler().sendMessageWithParams(ctx, SendMessageParams{
		Action:      gmproto.ActionType_LIST_CONVERSATIONS,
		Data:        req,
		MessageType: msgType,
	}))
}

func (c *Client) DeleteConversation(ctx context.Context, conversationID, phone string) error {
	_, err := c.UpdateConversation(ctx, &gmproto.UpdateConversationRequest{
		Action:         gmproto.ConversationActionStatus_DELETE,
		ConversationID: conversationID,
		Data: &gmproto.UpdateConversationRequest_DeleteData{
			DeleteData: &gmproto.DeleteConversationData{
				ConversationID: conversationID,
				Phone:          ptr.NonZero(phone),
			},
		},
	})
	return err
}

func (c *Client) ListContacts(ctx context.Context, pageToken string) (*gmproto.ListContactsResponse, error) {
	payload := &gmproto.ListContactsRequest{
		PageToken: pageToken,
		I1:        1,
		I2:        350,
		I3:        50,
	}
	actionType := gmproto.ActionType_LIST_CONTACTS
	return typedResponse[*gmproto.ListContactsResponse](c.getSessionHandler().sendMessage(ctx, actionType, payload))
}

func (c *Client) ListTopContacts(ctx context.Context) (*gmproto.ListTopContactsResponse, error) {
	payload := &gmproto.ListTopContactsRequest{
		Count: 8,
	}
	actionType := gmproto.ActionType_LIST_TOP_CONTACTS
	return typedResponse[*gmproto.ListTopContactsResponse](c.getSessionHandler().sendMessage(ctx, actionType, payload))
}

func (c *Client) GetOrCreateConversation(ctx context.Context, req *gmproto.GetOrCreateConversationRequest) (*gmproto.GetOrCreateConversationResponse, error) {
	actionType := gmproto.ActionType_GET_OR_CREATE_CONVERSATION
	return typedResponse[*gmproto.GetOrCreateConversationResponse](c.getSessionHandler().sendMessage(ctx, actionType, req))
}

func (c *Client) GetConversationType(ctx context.Context, conversationID string) (*gmproto.GetConversationTypeResponse, error) {
	payload := &gmproto.GetConversationTypeRequest{ConversationID: conversationID}
	actionType := gmproto.ActionType_GET_CONVERSATION_TYPE
	return typedResponse[*gmproto.GetConversationTypeResponse](c.getSessionHandler().sendMessage(ctx, actionType, payload))
}

func (c *Client) GetConversation(ctx context.Context, conversationID string) (*gmproto.Conversation, error) {
	payload := &gmproto.GetConversationRequest{ConversationID: conversationID}
	actionType := gmproto.ActionType_GET_CONVERSATION
	resp, err := typedResponse[*gmproto.GetConversationResponse](c.getSessionHandler().sendMessage(ctx, actionType, payload))
	if err != nil {
		return nil, err
	}
	return resp.GetConversation(), nil
}

func (c *Client) FetchMessages(ctx context.Context, conversationID string, count int64, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
	payload := &gmproto.ListMessagesRequest{ConversationID: conversationID, Count: count, Cursor: cursor}
	actionType := gmproto.ActionType_LIST_MESSAGES
	return typedResponse[*gmproto.ListMessagesResponse](c.getSessionHandler().sendMessage(ctx, actionType, payload))
}

func (c *Client) SendMessage(ctx context.Context, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
	actionType := gmproto.ActionType_SEND_MESSAGE
	return typedResponse[*gmproto.SendMessageResponse](c.getSessionHandler().sendUserMessage(ctx, actionType, payload))
}

func (c *Client) GetParticipantThumbnail(ctx context.Context, participantIDs ...string) (*gmproto.GetThumbnailResponse, error) {
	payload := &gmproto.GetThumbnailRequest{Identifiers: participantIDs}
	actionType := gmproto.ActionType_GET_PARTICIPANTS_THUMBNAIL
	return typedResponse[*gmproto.GetThumbnailResponse](c.getSessionHandler().sendMessage(ctx, actionType, payload))
}

func (c *Client) GetContactThumbnail(ctx context.Context, contactIDs ...string) (*gmproto.GetThumbnailResponse, error) {
	payload := &gmproto.GetThumbnailRequest{Identifiers: contactIDs}
	actionType := gmproto.ActionType_GET_CONTACTS_THUMBNAIL
	return typedResponse[*gmproto.GetThumbnailResponse](c.getSessionHandler().sendMessage(ctx, actionType, payload))
}

func (c *Client) UpdateConversation(ctx context.Context, payload *gmproto.UpdateConversationRequest) (*gmproto.UpdateConversationResponse, error) {
	actionType := gmproto.ActionType_UPDATE_CONVERSATION
	return typedResponse[*gmproto.UpdateConversationResponse](c.getSessionHandler().sendUserMessage(ctx, actionType, payload))
}

func (c *Client) LeaveRCSGroup(ctx context.Context, payload *gmproto.LeaveRCSGroupRequest) (*gmproto.LeaveRCSGroupResponse, error) {
	actionType := gmproto.ActionType_LEAVE_RCS_GROUP
	return typedResponse[*gmproto.LeaveRCSGroupResponse](c.getSessionHandler().sendUserMessage(ctx, actionType, payload))
}

func (c *Client) AddParticipantToRCSGroup(ctx context.Context, payload *gmproto.AddParticipantToRCSGroupRequest) (*gmproto.AddParticipantToRCSGroupResponse, error) {
	actionType := gmproto.ActionType_ADD_PARTICIPANT_TO_RCS_GROUP
	return typedResponse[*gmproto.AddParticipantToRCSGroupResponse](c.getSessionHandler().sendUserMessage(ctx, actionType, payload))
}

func (c *Client) RemoveParticipantFromRCSGroup(ctx context.Context, payload *gmproto.RemoveParticipantFromRCSGroupRequest) (*gmproto.RemoveParticipantFromRCSGroupResponse, error) {
	actionType := gmproto.ActionType_REMOVE_PARTICIPANT_FROM_RCS_GROUP
	return typedResponse[*gmproto.RemoveParticipantFromRCSGroupResponse](c.getSessionHandler().sendUserMessage(ctx, actionType, payload))
}

func (c *Client) SendReaction(ctx context.Context, payload *gmproto.SendReactionRequest) (*gmproto.SendReactionResponse, error) {
	actionType := gmproto.ActionType_SEND_REACTION
	return typedResponse[*gmproto.SendReactionResponse](c.getSessionHandler().sendUserMessage(ctx, actionType, payload))
}

func (c *Client) DeleteMessage(ctx context.Context, messageID string) (*gmproto.DeleteMessageResponse, error) {
	payload := &gmproto.DeleteMessageRequest{MessageID: messageID}
	actionType := gmproto.ActionType_DELETE_MESSAGE

	return typedResponse[*gmproto.DeleteMessageResponse](c.getSessionHandler().sendUserMessage(ctx, actionType, payload))
}

func (c *Client) MarkRead(ctx context.Context, conversationID, messageID string) error {
	sh := c.getSessionHandler()
	ch, requestID, err := sh.sendAsyncMessageWithID(ctx, SendMessageParams{
		Action: gmproto.ActionType_MESSAGE_READ,
		Data:   &gmproto.MessageReadRequest{ConversationID: conversationID, MessageID: messageID},
	})
	if err != nil {
		return err
	}
	time.AfterFunc(responseHardTimeout, func() {
		sh.cancelResponse(requestID, ch)
	})
	return nil
}

func (c *Client) SetTyping(ctx context.Context, convID string, typing bool, simPayload *gmproto.SIMPayload) error {
	return c.getSessionHandler().sendMessageNoResponse(ctx, SendMessageParams{
		Action: gmproto.ActionType_TYPING_UPDATES,
		Data: &gmproto.TypingUpdateRequest{
			Data:       &gmproto.TypingUpdateRequest_Data{ConversationID: convID, Typing: typing},
			SIMPayload: simPayload,
		},
	})
}

func (c *Client) UpdateSettings(ctx context.Context, payload *gmproto.SettingsUpdateRequest) error {
	return c.getSessionHandler().sendMessageNoResponse(ctx, SendMessageParams{
		Action: gmproto.ActionType_SETTINGS_UPDATE,
		Data:   payload,
	})
}

func (c *Client) SetActiveSession(ctx context.Context) error {
	return c.getUpdates(ctx, true)
}

func (c *Client) getUpdates(ctx context.Context, newSession bool) error {
	handler := c.getSessionHandler()
	if handler == nil {
		return ErrClientIsNil
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	handler.getUpdatesWaiters.Set(ctx, cancel)
	if handler.getUpdatesLock.Lock(ctx) {
		defer handler.getUpdatesLock.Unlock()
	}
	defer handler.getUpdatesWaiters.Delete(ctx)
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if newSession || c.CurrentSessionID() == "" {
		handler.ResetSessionID()
	}
	return handler.sendMessageNoResponse(ctx, SendMessageParams{
		Action:    gmproto.ActionType_GET_UPDATES,
		OmitTTL:   true,
		RequestID: c.CurrentSessionID(),
	})
}

func (c *Client) IsBugleDefault(ctx context.Context) (*gmproto.IsBugleDefaultResponse, error) {
	actionType := gmproto.ActionType_IS_BUGLE_DEFAULT
	return typedResponse[*gmproto.IsBugleDefaultResponse](c.getSessionHandler().sendMessage(ctx, actionType, nil))
}

func (c *Client) notifyDittoActivity(ctx context.Context) (chan *IncomingRPCMessage, string, error) {
	return c.getSessionHandler().sendAsyncMessageWithID(ctx, SendMessageParams{
		Action: gmproto.ActionType_NOTIFY_DITTO_ACTIVITY,
		Data:   &gmproto.NotifyDittoActivityRequest{Success: true},
	})
}

func (c *Client) ackBrowserPresence(ctx context.Context) {
	err := c.getSessionHandler().sendMessageNoResponse(ctx, SendMessageParams{
		Action: gmproto.ActionType_ACK_BROWSER_PRESENCE,
	})
	if err != nil {
		c.Logger.Warn().Err(err).Msg("Failed to ack browser presence")
	}
}

func (c *Client) GetFullSizeImage(ctx context.Context, messageID, actionMessageID string) (*gmproto.Message, error) {
	return c.getFullSizeImage(ctx, messageID, actionMessageID, true)
}

func (c *Client) GetFullSizeImageBackground(ctx context.Context, messageID, actionMessageID string) (*gmproto.Message, error) {
	return c.getFullSizeImage(ctx, messageID, actionMessageID, false)
}

func (c *Client) getFullSizeImage(ctx context.Context, messageID, actionMessageID string, userInitiated bool) (*gmproto.Message, error) {
	payload := &gmproto.GetFullSizeImageRequest{MessageID: messageID, ActionMessageID: actionMessageID}
	actionType := gmproto.ActionType_GET_FULL_SIZE_IMAGE

	send := c.getSessionHandler().sendMessage
	if userInitiated {
		send = c.getSessionHandler().sendUserMessage
	}
	response, err := typedResponse[*gmproto.GetFullSizeImageResponse](send(ctx, actionType, payload))
	if err != nil {
		return nil, err
	}
	return response.GetMessage(), nil
}
