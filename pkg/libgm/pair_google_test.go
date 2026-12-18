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

package libgm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/util/exhttp"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newTestClientForServer(t *testing.T, server *httptest.Server) *Client {
	t.Helper()
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	auth := NewAuthData()
	auth.Browser = &gmproto.Device{SourceID: "browser-test"}
	auth.Mobile = &gmproto.Device{SourceID: "+15550000000"}
	auth.DestRegID = uuid.New()
	auth.TachyonAuthToken = []byte("test-token")
	auth.SetCookies(map[string]string{"SID": "sid"})

	c := NewClient(auth, nil, zerolog.Nop(), exhttp.ClientSettings{})
	base := server.Client().Transport
	c.http.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		cloned.URL.Scheme = target.Scheme
		cloned.URL.Host = target.Host
		cloned.Host = target.Host
		return base.RoundTrip(cloned)
	})
	return c
}

func TestHandleRPCMsgConsumesSkipBeforeReceiveResponse(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	c := newTestClientForServer(t, server)
	c.skipCount = 1

	requestID := uuid.NewString()
	waitCh := c.sessionHandler.waitResponse(requestID)

	msgData, err := proto.Marshal(&gmproto.RPCMessageData{
		SessionID:       requestID,
		Action:          gmproto.ActionType_CREATE_GAIA_PAIRING_CLIENT_INIT,
		UnencryptedData: []byte("replayed-init"),
	})
	if err != nil {
		t.Fatal(err)
	}

	c.HandleRPCMsg(&gmproto.IncomingRPCMessage{
		ResponseID:  "old-gaia-response-id",
		BugleRoute:  gmproto.BugleRoute_DataEvent,
		MessageData: msgData,
	})

	if c.skipCount != 0 {
		t.Fatalf("skipCount = %d, want 0", c.skipCount)
	}

	select {
	case got := <-waitCh:
		if !got.IsOld {
			t.Fatal("expected matched response during skipCount replay to have IsOld = true")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for receiveResponse delivery")
	}

	c.sessionHandler.ackMapLock.Lock()
	acked := len(c.sessionHandler.ackMap) == 1 && c.sessionHandler.ackMap[0] == "old-gaia-response-id"
	c.sessionHandler.ackMapLock.Unlock()
	if !acked {
		t.Fatal("expected HandleRPCMsg to queue ACK for replayed response")
	}

	// A subsequent live DataEvent must not be falsely tagged IsOld.
	liveRequestID := uuid.NewString()
	liveWaitCh := c.sessionHandler.waitResponse(liveRequestID)
	liveData, err := proto.Marshal(&gmproto.RPCMessageData{
		SessionID:       liveRequestID,
		Action:          gmproto.ActionType_CREATE_GAIA_PAIRING_CLIENT_FINISHED,
		UnencryptedData: []byte("live-response"),
	})
	if err != nil {
		t.Fatal(err)
	}
	c.HandleRPCMsg(&gmproto.IncomingRPCMessage{
		ResponseID:  "live-gaia-response-id",
		BugleRoute:  gmproto.BugleRoute_DataEvent,
		MessageData: liveData,
	})
	select {
	case gotLive := <-liveWaitCh:
		if gotLive.IsOld {
			t.Fatal("expected live DataEvent after consumed skipCount to have IsOld = false")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for live receiveResponse delivery")
	}
}

func TestFinishGaiaPairingFlushesQueuedAcks(t *testing.T) {
	var ackHits atomic.Int32
	var c *Client

	finishPayload, err := proto.Marshal(&gmproto.GaiaPairingResponseContainer{})
	if err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/AckMessages"):
			ackHits.Add(1)
			_, _ = w.Write([]byte("[]"))
		case strings.HasSuffix(r.URL.Path, "/SendMessage"):
			_, _ = w.Write([]byte("[]"))
			var reqID string
			c.sessionHandler.responseWaitersLock.Lock()
			for id := range c.sessionHandler.responseWaiters {
				reqID = id
				break
			}
			c.sessionHandler.responseWaitersLock.Unlock()
			msgData, mErr := proto.Marshal(&gmproto.RPCMessageData{
				SessionID:       reqID,
				Action:          gmproto.ActionType_CREATE_GAIA_PAIRING_CLIENT_FINISHED,
				UnencryptedData: finishPayload,
			})
			if mErr == nil {
				go c.HandleRPCMsg(&gmproto.IncomingRPCMessage{
					ResponseID:  "pairing-finish-ack",
					BugleRoute:  gmproto.BugleRoute_DataEvent,
					MessageData: msgData,
				})
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	c = newTestClientForServer(t, server)
	var dummyConn io.ReadCloser = io.NopCloser(strings.NewReader(""))
	c.longPollingConn.Store(&dummyConn)

	ps := NewPairingSession(primaryDeviceID{RegID: uuid.NewString(), UnknownTS: 12345})
	ps.NextKey = make([]byte, 32)
	ps.FinishPayload = []byte("finish")
	ps.ServerInit = &gmproto.GaiaPairingResponseContainer{
		ConfirmedKeyDerivationVersion: 0,
	}

	if _, err := c.FinishGaiaPairing(context.Background(), ps); err != nil {
		t.Fatalf("FinishGaiaPairing error: %v", err)
	}
	if hits := ackHits.Load(); hits != 1 {
		t.Fatalf("/AckMessages hits after FinishGaiaPairing = %d, want 1", hits)
	}
	c.sessionHandler.ackMapLock.Lock()
	remaining := len(c.sessionHandler.ackMap)
	c.sessionHandler.ackMapLock.Unlock()
	if remaining != 0 {
		t.Fatalf("ackMap not empty after FinishGaiaPairing flush: %d", remaining)
	}

	// Expired caller context still flushes while the connection is live.
	expiredCtx, cancel := context.WithCancel(context.Background())
	cancel()
	c.sessionHandler.queueMessageAck("late-ack")
	c.flushPairingAcks(expiredCtx)
	if hits := ackHits.Load(); hits != 2 {
		t.Fatalf("/AckMessages hits after expired ctx fallback = %d, want 2", hits)
	}

	// After Disconnect tears down the connection, flushPairingAcks skips without sending.
	c.Disconnect()
	c.sessionHandler.queueMessageAck("after-disconnect")
	c.flushPairingAcks(expiredCtx)
	if hits := ackHits.Load(); hits != 2 {
		t.Fatalf("/AckMessages hits after Disconnect = %d, want 2", hits)
	}
	c.sessionHandler.ackMapLock.Lock()
	remaining = len(c.sessionHandler.ackMap)
	c.sessionHandler.ackMapLock.Unlock()
	if remaining != 1 {
		t.Fatalf("ackMap len after Disconnect = %d, want 1", remaining)
	}
}

func TestSendGaiaPairingMessageCancelsWaiterOnTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/SendMessage") {
			_, _ = w.Write([]byte("[]"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	c := newTestClientForServer(t, server)
	ps := NewPairingSession(primaryDeviceID{RegID: uuid.NewString()})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, err := c.sendGaiaPairingMessage(ctx, ps, gmproto.ActionType_CREATE_GAIA_PAIRING_CLIENT_INIT, []byte("init"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("sendGaiaPairingMessage error = %v, want context.DeadlineExceeded", err)
	}

	c.sessionHandler.responseWaitersLock.Lock()
	waiters := len(c.sessionHandler.responseWaiters)
	c.sessionHandler.responseWaitersLock.Unlock()
	if waiters != 0 {
		t.Fatalf("responseWaiters leaked on timeout: %d", waiters)
	}
}
