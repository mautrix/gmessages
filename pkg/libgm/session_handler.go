package libgm

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/util/exsync"
	"golang.org/x/exp/slices"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/util"
)

// ErrPhoneNotResponding is returned when the phone doesn't respond to a request within responseHardTimeout.
// The request was already accepted by the server, so the phone may still process it if it comes back online.
var ErrPhoneNotResponding = errors.New("phone did not respond to request")

// ErrConnectionClosed is returned for requests that were still waiting for a response when the client was disconnected.
var ErrConnectionClosed = errors.New("client disconnected before response was received")

var ErrNoServerResponse = errors.New("request was sent, but the server didn't respond")

var ErrResponseWasAccountChange = errors.New("phone sent an account change instead of a response")

var ErrPairingPermissionDenied = errors.New("requests to the phone keep getting permission denied")

const permissionDeniedLimit = 3

// pingShortCircuitTimeout is how long to wait for a response before poking the ditto pinger
// (which will send a PhoneNotResponding event if its ping doesn't get a response quickly either).
const pingShortCircuitTimeout = 5 * time.Second

// responseHardTimeout is how long to wait for the phone to respond to a request before giving up.
const responseHardTimeout = 60 * time.Second

const (
	maxAckBatchSize = 50
	ackBatchTimeout = 30 * time.Second
)

// maxQueuedAcks caps how many message acks are kept queued for retry when ack requests fail,
// so the queue can't grow unboundedly if the server is unreachable for a long time.
const maxQueuedAcks = 1024

type SessionHandler struct {
	client *Client

	responseWaiters     map[string]chan<- *IncomingRPCMessage
	responseWaitersLock sync.Mutex

	ackSendLock exsync.ChanMutex
	ackMapLock  sync.Mutex
	ackMap      []string
	ackTicker   *time.Ticker
	ackStop     chan struct{}

	sessionID         atomic.Pointer[string]
	getUpdatesLock    exsync.ChanMutex
	getUpdatesWaiters *exsync.Map[context.Context, context.CancelCauseFunc]

	permissionDenials atomic.Int32
}

func (s *SessionHandler) ResetSessionID() {
	if s != nil {
		s.sessionID.Store(new(uuid.NewString()))
	}
}

func (s *SessionHandler) sendMessageNoResponse(ctx context.Context, params SendMessageParams) error {
	requestID, payload, err := s.buildMessage(params)
	if err != nil {
		return err
	}

	s.client.Logger.Debug().
		Stringer("message_action", params.Action).
		Str("message_id", requestID).
		Msg("Sending request to phone (not expecting response)")
	return s.postMessage(ctx, payload)
}

func (s *SessionHandler) postMessage(ctx context.Context, payload proto.Message) error {
	url := util.SendMessageURL
	if s.client.AuthData.HasCookies() {
		url = util.SendMessageURLGoogle
	}
	_, err := typedHTTPResponse[*gmproto.OutgoingRPCResponse](
		s.client.makeProtobufHTTPRequestContext(ctx, url, payload, ContentTypePBLite, false),
	)
	if !errors.Is(err, events.ErrCallerNoPermission) {
		s.permissionDenials.Store(0)
	} else if s.permissionDenials.Add(1) == permissionDeniedLimit {
		s.client.triggerEvent(&events.ListenFatalError{Error: fmt.Errorf("%w: %w", ErrPairingPermissionDenied, err)})
	}
	return err
}

func (s *SessionHandler) sendAsyncMessageWithID(ctx context.Context, params SendMessageParams) (chan *IncomingRPCMessage, string, error) {
	requestID, payload, err := s.buildMessage(params)
	if err != nil {
		return nil, "", err
	}

	ch := s.waitResponse(requestID)
	s.client.Logger.Debug().
		Stringer("message_action", params.Action).
		Str("message_id", requestID).
		Msg("Sending request to phone")
	var requestWritten atomic.Bool
	traceCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				requestWritten.Store(true)
			}
		},
	})
	err = s.postMessage(traceCtx, payload)
	if err != nil {
		s.cancelResponse(requestID, ch)
		if requestWritten.Load() && !errors.As(err, &events.HTTPError{}) {
			err = fmt.Errorf("%w: %w", ErrNoServerResponse, err)
		}
		return nil, "", err
	}
	return ch, requestID, nil
}

func typedResponse[T proto.Message](resp *IncomingRPCMessage, err error) (casted T, retErr error) {
	if err != nil {
		retErr = err
		return
	} else if resp.Message.GetEncryptedData() == nil && resp.Message.GetEncryptedData2() != nil {
		retErr = ErrResponseWasAccountChange
		return
	}
	var ok bool
	casted, ok = resp.DecryptedMessage.(T)
	if !ok {
		retErr = fmt.Errorf("unexpected response type %T for %s, expected %T", resp.DecryptedMessage, resp.ResponseID, casted)
	}
	return
}

func (s *SessionHandler) waitResponse(requestID string) chan *IncomingRPCMessage {
	ch := make(chan *IncomingRPCMessage, 1)
	s.responseWaitersLock.Lock()
	s.responseWaiters[requestID] = ch
	s.responseWaitersLock.Unlock()
	return ch
}

func (s *SessionHandler) cancelResponse(requestID string, ch chan *IncomingRPCMessage) {
	s.responseWaitersLock.Lock()
	defer s.responseWaitersLock.Unlock()
	// Only close the channel if the response hasn't been claimed yet: receiveResponse
	// removes the waiter from the map (under the lock) before sending to the channel,
	// so closing an already-claimed channel here could panic that send.
	if _, ok := s.responseWaiters[requestID]; ok {
		delete(s.responseWaiters, requestID)
		close(ch)
	}
}

func (s *SessionHandler) cancelAllResponseWaiters() {
	for _, cancel := range s.getUpdatesWaiters.Iter() {
		cancel(ErrConnectionClosed)
	}
	s.responseWaitersLock.Lock()
	defer s.responseWaitersLock.Unlock()
	for requestID, ch := range s.responseWaiters {
		delete(s.responseWaiters, requestID)
		close(ch)
	}
}

func (s *SessionHandler) receiveResponse(msg *IncomingRPCMessage) bool {
	if msg.Message == nil {
		return false
	}
	if s.client.AuthData.HasCookies() {
		switch msg.Message.Action {
		case gmproto.ActionType_CREATE_GAIA_PAIRING_CLIENT_INIT, gmproto.ActionType_CREATE_GAIA_PAIRING_CLIENT_FINISHED:
		default:
			// Very hacky way to ignore weird messages that come before real responses
			// TODO figure out how to properly handle these
			if msg.Message.UnencryptedData != nil && msg.Message.EncryptedData == nil {
				return false
			}
		}
	}
	requestID := msg.Message.SessionID
	s.responseWaitersLock.Lock()
	ch, ok := s.responseWaiters[requestID]
	if !ok {
		s.responseWaitersLock.Unlock()
		return false
	}
	delete(s.responseWaiters, requestID)
	s.responseWaitersLock.Unlock()
	// Ditto activity is handled by the pinger directly
	if msg.Message.Action != gmproto.ActionType_NOTIFY_DITTO_ACTIVITY {
		s.client.onPhoneActivity("request response")
	}
	evt := s.client.Logger.Debug().
		Str("request_message_id", requestID).
		Str("response_message_id", msg.ResponseID)
	if msg.Message != nil {
		evt.Stringer("message_action", msg.Message.Action)
	}
	if s.client.Logger.GetLevel() == zerolog.TraceLevel {
		if msg.DecryptedData != nil {
			evt.Str("data", base64.StdEncoding.EncodeToString(msg.DecryptedData))
		}
		if msg.DecryptedMessage != nil {
			evt.Str("proto_name", string(msg.DecryptedMessage.ProtoReflect().Descriptor().FullName()))
		}
	}
	evt.Msg("Received response")
	ch <- msg
	return true
}

func (s *SessionHandler) sendMessageWithParams(ctx context.Context, params SendMessageParams) (*IncomingRPCMessage, error) {
	ch, requestID, err := s.sendAsyncMessageWithID(ctx, params)
	if err != nil {
		return nil, err
	}

	hardTimer := time.NewTimer(responseHardTimeout)
	defer hardTimer.Stop()

	// Only short-circuit requests made by the user, no need to timeout faster for background reqs
	var shortCircuit <-chan time.Time
	if params.UserInitiated {
		shortCircuitTimer := time.NewTimer(pingShortCircuitTimeout)
		defer shortCircuitTimer.Stop()
		shortCircuit = shortCircuitTimer.C
	}

	for {
		select {
		case resp, ok := <-ch:
			if !ok {
				return nil, ErrConnectionClosed
			}
			return resp, nil
		case <-ctx.Done():
			s.cancelResponse(requestID, ch)
			return nil, fmt.Errorf("%w: %w", ErrNoServerResponse, ctx.Err())
		case <-shortCircuit:
			// Notify the pinger in order to trigger an event that the phone isn't responding
			select {
			case s.client.pingShortCircuit <- struct{}{}:
			default:
			}
			// A nil channel blocks forever, so this only ever fires once per request.
			shortCircuit = nil
		case <-hardTimer.C:
			s.cancelResponse(requestID, ch)
			return nil, fmt.Errorf("%w in %s", ErrPhoneNotResponding, responseHardTimeout)
		}
	}
}

func (s *SessionHandler) sendMessage(ctx context.Context, actionType gmproto.ActionType, encryptedData proto.Message) (*IncomingRPCMessage, error) {
	return s.sendMessageWithParams(ctx, SendMessageParams{
		Action: actionType,
		Data:   encryptedData,
	})
}

func (s *SessionHandler) sendUserMessage(ctx context.Context, actionType gmproto.ActionType, encryptedData proto.Message) (*IncomingRPCMessage, error) {
	return s.sendMessageWithParams(ctx, SendMessageParams{
		Action:        actionType,
		Data:          encryptedData,
		UserInitiated: true,
	})
}

type SendMessageParams struct {
	Action gmproto.ActionType
	Data   proto.Message

	RequestID   string
	OmitTTL     bool
	CustomTTL   int64
	DontEncrypt bool
	MessageType gmproto.MessageType

	UserInitiated bool
}

func (s *SessionHandler) buildMessage(params SendMessageParams) (string, proto.Message, error) {
	if s == nil {
		return "", nil, ErrClientIsNil
	}
	var err error
	sessionID := s.client.CurrentSessionID()

	requestID := params.RequestID
	if requestID == "" {
		requestID = uuid.NewString()
	}

	if params.MessageType == 0 {
		params.MessageType = gmproto.MessageType_BUGLE_MESSAGE
	}

	snap := s.client.AuthData.snapshot()
	message := &gmproto.OutgoingRPCMessage{
		Mobile: snap.mobile,
		Data: &gmproto.OutgoingRPCMessage_Data{
			RequestID:  requestID,
			BugleRoute: gmproto.BugleRoute_DataEvent,
			MessageTypeData: &gmproto.OutgoingRPCMessage_Data_Type{
				EmptyArr:    &gmproto.EmptyArr{},
				MessageType: params.MessageType,
			},
		},
		Auth: &gmproto.OutgoingRPCMessage_Auth{
			RequestID:        requestID,
			TachyonAuthToken: snap.token,
			ConfigVersion:    util.ConfigMessage,
		},
		DestRegistrationIDs: []string{},
	}
	if s.client.AuthData != nil && s.client.AuthData.DestRegID != uuid.Nil {
		message.DestRegistrationIDs = append(message.DestRegistrationIDs, s.client.AuthData.DestRegID.String())
	}
	if params.CustomTTL != 0 {
		message.TTL = params.CustomTTL
	} else if !params.OmitTTL {
		message.TTL = snap.ttl
	}
	var encryptedData, unencryptedData []byte
	if params.Data != nil {
		var serializedData []byte
		serializedData, err = proto.Marshal(params.Data)
		if err != nil {
			return "", nil, err
		}
		if params.DontEncrypt {
			unencryptedData = serializedData
		} else {
			encryptedData, err = s.client.AuthData.RequestCrypto.Encrypt(serializedData)
			if err != nil {
				return "", nil, err
			}
		}
	}
	message.Data.MessageData, err = proto.Marshal(&gmproto.OutgoingRPCData{
		RequestID:            requestID,
		Action:               params.Action,
		UnencryptedProtoData: unencryptedData,
		EncryptedProtoData:   encryptedData,
		SessionID:            sessionID,
	})
	if err != nil {
		return "", nil, err
	}

	return requestID, message, err
}

func (s *SessionHandler) queueMessageAck(messageID string) {
	s.ackMapLock.Lock()
	defer s.ackMapLock.Unlock()
	if !slices.Contains(s.ackMap, messageID) {
		s.ackMap = append(s.ackMap, messageID)
		s.client.Logger.Trace().Any("message_id", messageID).Msg("Queued ack for message")
	} else {
		s.client.Logger.Trace().Any("message_id", messageID).Msg("Ack for message was already queued")
	}
}

func (s *SessionHandler) startAckInterval() {
	s.ackMapLock.Lock()
	defer s.ackMapLock.Unlock()
	if s.ackTicker != nil {
		return
	}
	ticker := time.NewTicker(5 * time.Second)
	stop := make(chan struct{})
	s.ackTicker = ticker
	s.ackStop = stop
	go func() {
		for {
			select {
			case <-ticker.C:
				s.sendAckRequest()
			case <-stop:
				return
			}
		}
	}()
}

func (s *SessionHandler) stopAckInterval() {
	s.ackMapLock.Lock()
	defer s.ackMapLock.Unlock()
	if s.ackTicker == nil {
		return
	}
	s.ackTicker.Stop()
	close(s.ackStop)
	s.ackTicker = nil
	s.ackStop = nil
}

func (s *SessionHandler) sendAckRequest() {
	if s == nil {
		return
	}
	s.sendAckRequestContext(s.client.Logger.WithContext(context.TODO()))
}

func (s *SessionHandler) sendAckRequestContext(ctx context.Context) {
	if s == nil {
		return
	}
	if !s.ackSendLock.Lock(ctx) {
		return
	}
	defer s.ackSendLock.Unlock()
	for ctx.Err() == nil {
		auth := s.client.AuthData
		snap := auth.snapshot()
		s.ackMapLock.Lock()
		if len(s.ackMap) == 0 || snap.browser == nil || len(snap.token) == 0 {
			s.ackMapLock.Unlock()
			return
		}
		dataToAck := s.ackMap
		s.ackMap = nil
		s.ackMapLock.Unlock()
		network := auth.AuthNetwork()
		url := util.AckMessagesURL
		if auth.HasCookies() {
			url = util.AckMessagesURLGoogle
		}
		for i := 0; i < len(dataToAck); i += maxAckBatchSize {
			batch := dataToAck[i:min(i+maxAckBatchSize, len(dataToAck))]
			ackMessages := make([]*gmproto.AckMessageRequest_Message, len(batch))
			for j, reqID := range batch {
				ackMessages[j] = &gmproto.AckMessageRequest_Message{
					RequestID: reqID,
					Device:    snap.browser,
				}
			}
			payload := &gmproto.AckMessageRequest{
				AuthData: &gmproto.AuthMessage{
					RequestID:        uuid.NewString(),
					TachyonAuthToken: snap.token,
					Network:          network,
					ConfigVersion:    util.ConfigMessage,
				},
				EmptyArr: &gmproto.EmptyArr{},
				Acks:     ackMessages,
			}
			reqCtx, cancelReq := context.WithTimeout(ctx, ackBatchTimeout)
			_, err := typedHTTPResponse[*gmproto.OutgoingRPCResponse](
				s.client.makeProtobufHTTPRequestContext(reqCtx, url, payload, ContentTypePBLite, false),
			)
			cancelReq()
			if err != nil {
				remaining := dataToAck[i:]
				// Unacked messages may stall event delivery, so re-queue them to retry on the next tick.
				s.ackMapLock.Lock()
				combined := append(remaining, s.ackMap...)
				if len(combined) <= maxQueuedAcks {
					s.ackMap = combined
					s.client.Logger.Err(err).Strs("message_ids", remaining).Msg("Failed to send acks, re-queued for retry")
				} else {
					dropCount := len(combined) - maxQueuedAcks
					dropped := combined[:dropCount]
					s.ackMap = append([]string(nil), combined[dropCount:]...)
					s.client.Logger.Err(err).Strs("message_ids", dropped).Msg("Failed to send acks, dropping oldest as retry queue is full")
				}
				s.ackMapLock.Unlock()
				return
			}
			s.client.Logger.Trace().Strs("message_ids", batch).Msg("Sent acks")
		}
	}
}
