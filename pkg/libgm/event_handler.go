package libgm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/crypto"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

type IncomingRPCMessage struct {
	*gmproto.IncomingRPCMessage

	IsOld bool

	Pair *gmproto.RPCPairData
	Gaia *gmproto.RPCGaiaData

	Message          *gmproto.RPCMessageData
	DecryptedData    []byte
	DecryptedMessage proto.Message
}

var ErrPairingKeysRejected = errors.New("data from the phone keeps failing to decrypt")

const hmacFailureLimit = 20

var responseType = map[gmproto.ActionType]proto.Message{
	gmproto.ActionType_IS_BUGLE_DEFAULT:           &gmproto.IsBugleDefaultResponse{},
	gmproto.ActionType_GET_UPDATES:                &gmproto.UpdateEvents{},
	gmproto.ActionType_LIST_CONVERSATIONS:         &gmproto.ListConversationsResponse{},
	gmproto.ActionType_NOTIFY_DITTO_ACTIVITY:      &gmproto.NotifyDittoActivityResponse{},
	gmproto.ActionType_GET_CONVERSATION_TYPE:      &gmproto.GetConversationTypeResponse{},
	gmproto.ActionType_GET_CONVERSATION:           &gmproto.GetConversationResponse{},
	gmproto.ActionType_LIST_MESSAGES:              &gmproto.ListMessagesResponse{},
	gmproto.ActionType_SEND_MESSAGE:               &gmproto.SendMessageResponse{},
	gmproto.ActionType_SEND_REACTION:              &gmproto.SendReactionResponse{},
	gmproto.ActionType_DELETE_MESSAGE:             &gmproto.DeleteMessageResponse{},
	gmproto.ActionType_GET_PARTICIPANTS_THUMBNAIL: &gmproto.GetThumbnailResponse{},
	gmproto.ActionType_GET_CONTACTS_THUMBNAIL:     &gmproto.GetThumbnailResponse{},
	gmproto.ActionType_LIST_CONTACTS:              &gmproto.ListContactsResponse{},
	gmproto.ActionType_LIST_TOP_CONTACTS:          &gmproto.ListTopContactsResponse{},
	gmproto.ActionType_GET_OR_CREATE_CONVERSATION: &gmproto.GetOrCreateConversationResponse{},
	gmproto.ActionType_UPDATE_CONVERSATION:        &gmproto.UpdateConversationResponse{},
	gmproto.ActionType_GET_FULL_SIZE_IMAGE:        &gmproto.GetFullSizeImageResponse{},
	gmproto.ActionType_PRE_FETCH_CONTACTS:         &gmproto.ListContactsResponse{},
	gmproto.ActionType_FETCH_BLOCKED_CONTACTS:     &gmproto.ListContactsResponse{},

	gmproto.ActionType_LEAVE_RCS_GROUP:                   &gmproto.LeaveRCSGroupResponse{},
	gmproto.ActionType_ADD_PARTICIPANT_TO_RCS_GROUP:      &gmproto.AddParticipantToRCSGroupResponse{},
	gmproto.ActionType_REMOVE_PARTICIPANT_FROM_RCS_GROUP: &gmproto.RemoveParticipantFromRCSGroupResponse{},
}

func GetResponseTypeMap() map[gmproto.ActionType]proto.Message {
	return responseType
}

func (c *Client) decryptInternalMessage(data *gmproto.IncomingRPCMessage, loggedIn bool) (*IncomingRPCMessage, error) {
	msg := &IncomingRPCMessage{
		IncomingRPCMessage: data,
	}
	switch data.BugleRoute {
	case gmproto.BugleRoute_PairEvent:
		msg.Pair = &gmproto.RPCPairData{}
		err := proto.Unmarshal(data.GetMessageData(), msg.Pair)
		if err != nil {
			c.Logger.Trace().
				Str("data", base64.StdEncoding.EncodeToString(msg.GetMessageData())).
				Msg("Errored pair event content")
			return nil, fmt.Errorf("failed to decode pair event: %w", err)
		}
	case gmproto.BugleRoute_GaiaEvent:
		msg.Gaia = &gmproto.RPCGaiaData{}
		err := proto.Unmarshal(data.GetMessageData(), msg.Gaia)
		if err != nil {
			c.Logger.Trace().
				Str("data", base64.StdEncoding.EncodeToString(msg.GetMessageData())).
				Msg("Errored gaia event content")
			return nil, fmt.Errorf("failed to decode gaia event: %w", err)
		}
	case gmproto.BugleRoute_DataEvent:
		msg.Message = &gmproto.RPCMessageData{}
		err := proto.Unmarshal(data.GetMessageData(), msg.Message)
		if err != nil {
			c.Logger.Trace().
				Str("data", base64.StdEncoding.EncodeToString(msg.GetMessageData())).
				Msg("Errored data event content")
			return nil, fmt.Errorf("failed to decode data event: %w", err)
		}
		if c.skipPrePairingDataEvents(loggedIn) {
			return msg, nil
		}
		responseStruct, ok := responseType[msg.Message.GetAction()]
		if ok {
			msg.DecryptedMessage = responseStruct.ProtoReflect().New().Interface()
		}
		if msg.Message.EncryptedData != nil {
			msg.DecryptedData, err = c.AuthData.RequestCrypto.Decrypt(msg.Message.EncryptedData)
			if err != nil {
				return nil, fmt.Errorf("failed to decrypt data event: %w", err)
			}
			if msg.DecryptedMessage != nil {
				err = proto.Unmarshal(msg.DecryptedData, msg.DecryptedMessage)
				if err != nil {
					c.Logger.Trace().
						Str("data", base64.StdEncoding.EncodeToString(msg.DecryptedData)).
						Msg("Errored decrypted data event content")
					return nil, fmt.Errorf("failed to decode decrypted data event: %w", err)
				}
				fillMissingIDs(msg.DecryptedMessage)
			}
		} else if msg.Message.EncryptedData2 != nil {
			msg.DecryptedData, err = c.AuthData.RequestCrypto.Decrypt(msg.Message.EncryptedData2)
			if err != nil {
				return nil, fmt.Errorf("failed to decrypt field 2 in data event: %w", err)
			}
			var ed2c gmproto.EncryptedData2Container
			err = proto.Unmarshal(msg.DecryptedData, &ed2c)
			if err != nil {
				c.Logger.Trace().
					Str("data", base64.StdEncoding.EncodeToString(msg.DecryptedData)).
					Msg("Errored decrypted data event content")
				return nil, fmt.Errorf("failed to decode decrypted field 2 data event: %w", err)
			}
			c.Logger.Debug().
				Str("message_id", data.ResponseID).
				Str("request_id", msg.Message.SessionID).
				Stringer("message_action", msg.Message.Action).
				Int("data_length", len(msg.DecryptedData)).
				Int("unknown_length", len(ed2c.ProtoReflect().GetUnknown())).
				Bool("has_account_change", ed2c.AccountChange != nil).
				Msg("Got data event with encrypted data in field 11")
			// Hacky hack to have User.handleAccountChange do the right-ish thing on startup
			if strings.ContainsRune(ed2c.GetAccountChange().GetAccount(), '@') {
				c.triggerEvent(&events.AccountChange{
					AccountChangeOrSomethingEvent: ed2c.GetAccountChange(),
					IsFake:                        true,
				})
			}
		}
	default:
		return nil, fmt.Errorf("unknown bugle route %d", data.BugleRoute)
	}
	return msg, nil
}

func fillMissingConversationIDs(conv *gmproto.Conversation) {
	if conv == nil {
		return
	}
	if conv.ConversationID == "" {
		conv.ConversationID = conv.GetSomeKindOfGroupID().GetConversationID()
	}
	if conv.LatestMessageID == "" {
		conv.LatestMessageID = conv.GetLatestMessageAnotherID().GetMessageID()
	}
}

func fillMissingMessageIDs(msg *gmproto.Message) {
	if msg == nil {
		return
	}
	if msg.MessageID == "" {
		msg.MessageID = msg.GetAnotherMessageID().GetMessageID()
	}
	if msg.ConversationID == "" {
		msg.ConversationID = msg.GetSomeKindOfGroupID().GetConversationID()
	}
}

func fillMissingIDs(data proto.Message) {
	switch typed := data.(type) {
	case *gmproto.UpdateEvents:
		for _, conv := range typed.GetConversationEvent().GetData() {
			fillMissingConversationIDs(conv)
		}
		for _, msg := range typed.GetMessageEvent().GetData() {
			fillMissingMessageIDs(msg)
		}
	case *gmproto.ListConversationsResponse:
		for _, conv := range typed.GetConversations() {
			fillMissingConversationIDs(conv)
		}
	case *gmproto.GetConversationResponse:
		fillMissingConversationIDs(typed.GetConversation())
	case *gmproto.GetOrCreateConversationResponse:
		fillMissingConversationIDs(typed.GetConversation())
	case *gmproto.ListMessagesResponse:
		for _, msg := range typed.GetMessages() {
			fillMissingMessageIDs(msg)
		}
	}
}

func (c *Client) deduplicateHash(id string, hash [32]byte) bool {
	const recentUpdatesLen = len(c.recentUpdates)
	for i := c.recentUpdatesPtr + recentUpdatesLen - 1; i >= c.recentUpdatesPtr; i-- {
		if c.recentUpdates[i%recentUpdatesLen].id == id {
			if c.recentUpdates[i%recentUpdatesLen].hash == hash {
				return true
			} else {
				break
			}
		}
	}
	c.recentUpdates[c.recentUpdatesPtr] = updateDedupItem{id: id, hash: hash}
	c.recentUpdatesPtr = (c.recentUpdatesPtr + 1) % recentUpdatesLen
	return false
}

func (c *Client) logContent(res *IncomingRPCMessage, thingID string, contentHash []byte) {
	if c.Logger.Trace().Enabled() && (res.DecryptedData != nil || res.DecryptedMessage != nil) {
		evt := c.Logger.Trace().Bool("is_old", res.IsOld)
		if res.DecryptedMessage != nil {
			evt.Str("proto_name", string(res.DecryptedMessage.ProtoReflect().Descriptor().FullName()))
		}
		if res.DecryptedData != nil {
			evt.Str("data", base64.StdEncoding.EncodeToString(res.DecryptedData))
			if contentHash != nil {
				evt.Str("thing_id", thingID)
				evt.Hex("data_hash", contentHash)
			}
		} else {
			evt.Str("data", "<null>")
		}
		evt.Msg("Got event")
	}
}

func (c *Client) deduplicateUpdate(id string, msg *IncomingRPCMessage) bool {
	if msg.DecryptedData != nil {
		contentHash := sha256.Sum256(msg.DecryptedData)
		if c.deduplicateHash(id, contentHash) {
			c.Logger.Trace().
				Str("thing_id", id).
				Hex("data_hash", contentHash[:]).
				Bool("is_old", msg.IsOld).
				Msg("Ignoring duplicate update")
			return true
		}
		c.logContent(msg, id, contentHash[:])
	}
	return false
}

func (c *Client) skipPrePairingDataEvents(loggedIn bool) bool {
	return !loggedIn && (c.AuthData.IsGoogleAccount() || c.AuthData.snapshot().browser == nil)
}

func isPrePairingMessage(rawMsg *gmproto.IncomingRPCMessage, destPairedAt time.Time) bool {
	startExecute := rawMsg.GetStartExecute()
	if startExecute == 0 || startExecute > math.MaxInt64 || destPairedAt.IsZero() {
		return false
	}
	return time.UnixMicro(int64(startExecute)).Before(destPairedAt)
}

func (c *Client) HandleRPCMsg(rawMsg *gmproto.IncomingRPCMessage) {
	c.handleRPCMsg(rawMsg, true, false)
}

func (c *Client) handleRPCMsg(rawMsg *gmproto.IncomingRPCMessage, loggedIn, isOld bool) {
	msg, err := c.decryptInternalMessage(rawMsg, loggedIn)
	if err != nil {
		snap := c.AuthData.snapshot()
		var fatal bool
		if errors.Is(err, crypto.ErrHMACMismatch) && !isOld &&
			rawMsg.GetBrowser().GetSourceID() == snap.browser.GetSourceID() &&
			rawMsg.GetMobile().GetSourceID() == snap.mobile.GetSourceID() &&
			!isPrePairingMessage(rawMsg, snap.destPairedAt) &&
			c.hmacFailures.Add(1) == hmacFailureLimit {
			fatal = true
		}
		evt := c.Logger.Err(err).
			Str("message_id", rawMsg.ResponseID).
			Stringer("bugle_route", rawMsg.BugleRoute).
			Stringer("message_type", rawMsg.MessageType).
			Bool("google_account", c.AuthData.IsGoogleAccount()).
			Bool("mobile_matches", rawMsg.GetMobile().GetSourceID() == snap.mobile.GetSourceID()).
			Bool("browser_matches", rawMsg.GetBrowser().GetSourceID() == snap.browser.GetSourceID()).
			Str("timestamp", rawMsg.GetTimestamp()).
			Uint64("start_execute", rawMsg.GetStartExecute()).
			Bool("in_startup_batch", isOld).
			Int32("hmac_failures", c.hmacFailures.Load())
		if !snap.destPairedAt.IsZero() {
			evt = evt.Time("dest_paired_at", snap.destPairedAt)
		}
		evt.Msg("Failed to decode incoming RPC message")
		c.sessionHandler.queueMessageAck(rawMsg.ResponseID)
		if fatal {
			c.triggerEvent(&events.ListenFatalError{Error: fmt.Errorf("%w: %d data events in a row failed to decrypt", ErrPairingKeysRejected, hmacFailureLimit)})
		}
		return
	}
	if msg.DecryptedData != nil {
		c.hmacFailures.Store(0)
	}

	if c.sessionHandler.receiveResponse(msg) {
		c.sessionHandler.queueMessageAck(msg.ResponseID)
		return
	}
	if msg.BugleRoute == gmproto.BugleRoute_DataEvent && c.skipPrePairingDataEvents(loggedIn) {
		if isOld || !c.gaiaFinishSent.Load() {
			c.sessionHandler.queueMessageAck(msg.ResponseID)
		}
		return
	}
	c.sessionHandler.queueMessageAck(msg.ResponseID)
	logEvt := c.Logger.Debug().
		Str("message_id", msg.ResponseID).
		Stringer("bugle_route", msg.BugleRoute)
	if msg.Message != nil {
		logEvt.Stringer("message_action", msg.Message.Action)
	}
	logEvt.Msg("Received message")
	switch msg.BugleRoute {
	case gmproto.BugleRoute_PairEvent:
		c.handlePairingEvent(msg)
	case gmproto.BugleRoute_GaiaEvent:
		c.handleGaiaPairingEvent(msg)
	case gmproto.BugleRoute_DataEvent:
		msg.IsOld = isOld
		if !msg.IsOld {
			c.onPhoneActivity("data event")
		}
		c.handleUpdatesEvent(msg)
	}
}

type WrappedMessage struct {
	*gmproto.Message
	IsOld bool
	Data  []byte
}

var hackyLoggedOutBytes = []byte{0x72, 0x00}

func (c *Client) handleUpdatesEvent(msg *IncomingRPCMessage) {
	switch msg.Message.Action {
	case gmproto.ActionType_GET_UPDATES:
		if msg.DecryptedData == nil && bytes.Equal(msg.Message.UnencryptedData, hackyLoggedOutBytes) {
			if destPairedAt := c.AuthData.snapshot().destPairedAt; isPrePairingMessage(msg.IncomingRPCMessage, destPairedAt) {
				c.Logger.Debug().
					Str("message_id", msg.ResponseID).
					Uint64("start_execute", msg.GetStartExecute()).
					Time("dest_paired_at", destPairedAt).
					Msg("Ignoring pre-pairing logout event")
				return
			}
			ackCtx, cancel := context.WithTimeout(c.Logger.WithContext(context.Background()), 5*time.Second)
			c.sessionHandler.sendAckRequestContext(ackCtx)
			cancel()
			c.triggerEvent(&events.GaiaLoggedOut{})
			return
		}
		if !msg.IsOld {
			c.bumpNextDataReceiveCheck(c.dataReceiveCheckInterval)
		}
		data, ok := msg.DecryptedMessage.(*gmproto.UpdateEvents)
		if !ok {
			c.Logger.Error().
				Type("data_type", msg.DecryptedMessage).
				Bool("is_old", msg.IsOld).
				Msg("Unexpected data type in GET_UPDATES event")
			return
		}

		switch evt := data.Event.(type) {
		case *gmproto.UpdateEvents_UserAlertEvent:
			c.logContent(msg, "", nil)
			if msg.IsOld {
				return
			}
			c.triggerEvent(evt.UserAlertEvent)

		case *gmproto.UpdateEvents_SettingsEvent:
			c.Logger.Debug().
				Str("data", base64.StdEncoding.EncodeToString(msg.DecryptedData)).
				Bool("is_old", msg.IsOld).
				Msg("Got settings event")
			c.triggerEvent(evt.SettingsEvent)

		case *gmproto.UpdateEvents_ConversationEvent:
			for _, part := range evt.ConversationEvent.GetData() {
				if c.deduplicateUpdate(part.GetConversationID(), msg) {
					return
				} else if msg.IsOld {
					c.Logger.Debug().Str("conv_id", part.ConversationID).Msg("Ignoring old conversation event")
					continue
				}
				c.triggerEvent(part)
			}

		case *gmproto.UpdateEvents_MessageEvent:
			for _, part := range evt.MessageEvent.GetData() {
				if c.deduplicateUpdate(part.GetMessageID(), msg) {
					return
				}
				c.triggerEvent(&WrappedMessage{
					Message: part,
					IsOld:   msg.IsOld,
					Data:    msg.DecryptedData,
				})
			}

		case *gmproto.UpdateEvents_TypingEvent:
			c.logContent(msg, "", nil)
			if msg.IsOld {
				return
			}
			c.triggerEvent(evt.TypingEvent.GetData())

		case *gmproto.UpdateEvents_BrowserPresenceCheckEvent:
			c.Logger.Trace().Msg("Got browser presence check, sending ack")
			go c.ackBrowserPresence(c.Logger.WithContext(context.TODO()))

		case *gmproto.UpdateEvents_AccountChange:
			c.logContent(msg, "", nil)
			c.triggerEvent(&events.AccountChange{
				AccountChangeOrSomethingEvent: evt.AccountChange,
			})

		default:
			c.Logger.Warn().
				Str("evt_data", base64.StdEncoding.EncodeToString(msg.GetMessageData())).
				Str("decrypted_data", base64.StdEncoding.EncodeToString(msg.DecryptedData)).
				Msg("Got unknown event type")
		}
	default:
		c.Logger.Debug().
			Str("request_id", msg.Message.SessionID).
			Str("action_type", msg.Message.Action.String()).
			Bool("is_old", msg.IsOld).
			Msg("Got unexpected response")
		c.Logger.Trace().
			Str("request_id", msg.Message.SessionID).
			Str("evt_data", base64.StdEncoding.EncodeToString(msg.GetMessageData())).
			Msg("Unexpected response data")
	}
}
