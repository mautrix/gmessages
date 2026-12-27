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
	"errors"
	"strings"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

func isSuccessfullySentStatus(status gmproto.MessageStatusType) bool {
	switch status {
	case gmproto.MessageStatusType_OUTGOING_DELIVERED, gmproto.MessageStatusType_OUTGOING_COMPLETE, gmproto.MessageStatusType_OUTGOING_DISPLAYED:
		return true
	default:
		return false
	}
}

func isOutgoingPreSendStatus(status gmproto.MessageStatusType) bool {
	switch status {
	case gmproto.MessageStatusType_OUTGOING_DRAFT,
		gmproto.MessageStatusType_OUTGOING_YET_TO_SEND,
		gmproto.MessageStatusType_OUTGOING_SENDING,
		gmproto.MessageStatusType_OUTGOING_RESENDING,
		gmproto.MessageStatusType_OUTGOING_AWAITING_RETRY,
		gmproto.MessageStatusType_OUTGOING_SEND_AFTER_PROCESSING,
		gmproto.MessageStatusType_OUTGOING_SCHEDULED,
		gmproto.MessageStatusType_OUTGOING_VALIDATING:
		return true
	default:
		return false
	}
}

func getFailMessage(status gmproto.MessageStatusType) string {
	switch status {
	case gmproto.MessageStatusType_OUTGOING_FAILED_TOO_LARGE:
		return "too large"
	case gmproto.MessageStatusType_OUTGOING_FAILED_RECIPIENT_LOST_RCS:
		return "recipient lost RCS support"
	case gmproto.MessageStatusType_OUTGOING_FAILED_RECIPIENT_LOST_ENCRYPTION:
		return "recipient lost encryption support"
	case gmproto.MessageStatusType_OUTGOING_FAILED_RECIPIENT_DID_NOT_DECRYPT,
		gmproto.MessageStatusType_OUTGOING_FAILED_RECIPIENT_DID_NOT_DECRYPT_NO_MORE_RETRY:
		return "recipient failed to decrypt message"
	case gmproto.MessageStatusType_OUTGOING_FAILED_TO_ENCRYPT:
		return "failed to encrypt message"
	case gmproto.MessageStatusType_OUTGOING_FAILED_RECIPIENT_NEGATIVE_DELIVERY:
		return "message delivery failed"
	case gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC:
		return "generic carrier error, check google messages and try again"
	case gmproto.MessageStatusType_OUTGOING_FAILED_NO_RETRY_NO_FALLBACK:
		return "no fallback error"
	case gmproto.MessageStatusType_OUTGOING_FAILED_EMERGENCY_NUMBER:
		return "emergency number error"
	case gmproto.MessageStatusType_OUTGOING_CANCELED:
		return "canceled"
	default:
		return ""
	}
}

const MMSProbablyTooLargeSize = 1024 * 1024

func (gc *GMClient) getGenericFailMessage(msg *gmproto.Message) string {
	if msg.GetType() < 1 || msg.GetType() > 3 {
		return ""
	}
	if msg.GetType() == 2 {
		for _, part := range msg.GetMessageInfo() {
			media := part.GetMediaContent()
			if media.GetFormat() > gmproto.MediaFormats_IMAGE_UNSPECIFIED && media.GetSize() > MMSProbablyTooLargeSize {
				return MMSTooLargeMessage
			}
		}
	}
	if isDefault := gc.Meta.Settings.IsDefaultSMSApp; isDefault != nil && !*isDefault {
		return NotDefaultSMSAppMessage
	}
	return ""
}

func wrapStatusInError(status gmproto.MessageStatusType) error {
	errorMessage := getFailMessage(status)
	if errorMessage == "" {
		return nil
	}
	errCode := errors.New(strings.TrimPrefix(status.String(), "OUTGOING_"))
	msgStatus := bridgev2.WrapErrorInStatus(errCode).
		WithMessage(errorMessage).
		WithIsCertain(true).
		WithSendNotice(true)
	switch status {
	case gmproto.MessageStatusType_OUTGOING_FAILED_TOO_LARGE:
		msgStatus = msgStatus.WithErrorReason(event.MessageStatusUnsupported).WithStatus(event.MessageStatusFail)
	case gmproto.MessageStatusType_OUTGOING_FAILED_NO_RETRY_NO_FALLBACK,
		gmproto.MessageStatusType_OUTGOING_FAILED_EMERGENCY_NUMBER:
		msgStatus = msgStatus.WithStatus(event.MessageStatusFail)
	}
	return msgStatus
}
