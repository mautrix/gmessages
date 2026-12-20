// mautrix-gmessages - A Matrix-Google Messages puppeting bridge.
// Copyright (C) 2026 Tulir Asokan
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
	"testing"

	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

// rbmMessage builds an incoming RCS message shaped like the ones the phone sends
// for an RBM rich card: a text part followed by a bot message part with no media.
func rbmMessage(t *testing.T, parts ...*gmproto.MessageInfo) *libgm.WrappedMessage {
	t.Helper()
	msg := &gmproto.Message{
		MessageID:      "1",
		ConversationID: "2",
		ParticipantID:  "3",
		Type:           4,
		MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
		MessageInfo:    parts,
	}
	// Round-trip through the wire format so the test sees what the bridge would decode.
	data, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var decoded gmproto.Message
	if err = proto.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	return &libgm.WrappedMessage{Message: &decoded}
}

func textInfo(text string) *gmproto.MessageInfo {
	return &gmproto.MessageInfo{
		ActionMessageID: proto.String("10"),
		Data:            &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: text}},
	}
}

func botMessageInfo() *gmproto.MessageInfo {
	return &gmproto.MessageInfo{
		ActionMessageID: proto.String("11"),
		Data: &gmproto.MessageInfo_MediaContent{MediaContent: &gmproto.MediaContent{
			Format:   gmproto.MediaFormats_APP_UNSPECIFIED,
			MimeType: "application/vnd.gsma.botmessage.v1.0+json",
		}},
	}
}

func convertForTest(t *testing.T, msg *libgm.WrappedMessage) *bridgev2.ConvertedMessage {
	t.Helper()
	ctx := zerolog.Nop().WithContext(context.Background())
	portal := &bridgev2.Portal{Portal: &database.Portal{RoomType: database.RoomTypeDM}}
	return (&GMClient{}).ConvertGoogleMessage(ctx, portal, nil, msg, true)
}

func TestConvertRBMRichCardBridgesText(t *testing.T) {
	msg := rbmMessage(t, textInfo("Your flight is ready for check-in."), botMessageInfo())
	cm := convertForTest(t, msg)
	if len(cm.Parts) != 1 {
		t.Fatalf("got %d parts, want 1", len(cm.Parts))
	}
	content := cm.Parts[0].Content
	if content.MsgType != event.MsgText {
		t.Errorf("got msgtype %s, want %s", content.MsgType, event.MsgText)
	}
	if content.Body != "Your flight is ready for check-in." {
		t.Errorf("got body %q", content.Body)
	}
	if cm.Parts[0].DBMetadata.(*MessageMetadata).MediaPending {
		t.Error("text part is marked as pending media")
	}
	if (&MessageEvent{WrappedMessage: msg}).hasInProgressMedia() {
		t.Error("bot message part counts as in-progress media")
	}
	edited, _ := DBMessages{{Metadata: cm.Parts[0].DBMetadata}}.MessageWasEdited(msg.Message)
	if edited {
		t.Error("unchanged rich card update is treated as an edit")
	}
}

func TestConvertPendingMediaKeepsPlaceholder(t *testing.T) {
	msg := rbmMessage(t, textInfo("caption"), &gmproto.MessageInfo{
		ActionMessageID: proto.String("11"),
		Data: &gmproto.MessageInfo_MediaContent{MediaContent: &gmproto.MediaContent{
			Format:   gmproto.MediaFormats_IMAGE_JPEG,
			MimeType: "image/jpeg",
		}},
	})
	cm := convertForTest(t, msg)
	if len(cm.Parts) != 1 || !cm.Parts[0].DBMetadata.(*MessageMetadata).MediaPending {
		t.Fatal("image without a media ID did not produce a pending placeholder")
	}
	if !(&MessageEvent{WrappedMessage: msg}).hasInProgressMedia() {
		t.Error("image without a media ID is not in-progress media")
	}
}
