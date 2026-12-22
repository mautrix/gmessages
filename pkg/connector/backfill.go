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
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

var _ bridgev2.BackfillingNetworkAPI = (*GMClient)(nil)

func makePaginationCursor(cursor *gmproto.Cursor) networkid.PaginationCursor {
	if cursor == nil {
		return ""
	}
	return networkid.PaginationCursor(fmt.Sprintf("%s:%d", cursor.LastItemID, cursor.LastItemTimestamp))
}

func parsePaginationCursor(cursor networkid.PaginationCursor) (*gmproto.Cursor, error) {
	var id int64
	var ts int64
	_, err := fmt.Sscanf(string(cursor), "%d:%d", &id, &ts)
	if err != nil {
		return nil, fmt.Errorf("failed to parse pagination cursor: %w", err)
	}
	return &gmproto.Cursor{
		LastItemID:        strconv.FormatInt(id, 10),
		LastItemTimestamp: ts,
	}, nil
}

type backfillBundleData struct {
	LatestMessageID string
}

// Allow messages that pre-date the anchor message if they are: sent by us and within this timeframe,
// this allows messages that send late on the phone side to be updated and have the correct send status.
const pendingSendMaxAge = 24 * time.Hour

func mayResolvePendingSend(msg *gmproto.Message, msgTS time.Time) bool {
	return msg.GetTmpID() != "" && time.Since(msgTS) < pendingSendMaxAge
}

func (gc *GMClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	if gc.Client == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	convID, err := gc.conversationIDForPortal(ctx, params.Portal)
	if err != nil {
		return nil, err
	}
	var cursor, anchorMsgCursor *gmproto.Cursor
	if params.Cursor != "" {
		cursor, _ = parsePaginationCursor(params.Cursor)
	}
	var anchorTS time.Time
	var anchorMsgID string
	if params.AnchorMessage != nil {
		anchorMsgID, err = gc.ParseMessageID(params.AnchorMessage.ID)
		if err != nil {
			return nil, fmt.Errorf("failed to parse anchor message ID: %w", err)
		}
		anchorTS = params.AnchorMessage.Timestamp
		if !params.Forward {
			tsMilli := anchorTS.UnixMilli()
			anchorMsgCursor = &gmproto.Cursor{
				LastItemID:        anchorMsgID,
				LastItemTimestamp: tsMilli,
			}
			if cursor == nil || tsMilli < cursor.LastItemTimestamp {
				cursor = anchorMsgCursor
			}
		}
	}
	var latestMessageID string
	if bundle, ok := params.BundledData.(*backfillBundleData); ok && params.Forward {
		latestMessageID = bundle.LatestMessageID
	}
	resp, err := gc.Client.FetchMessages(ctx, convID, int64(params.Count), cursor)
	if err != nil {
		return nil, err
	}
	zerolog.Ctx(ctx).Debug().
		Str("param_cursor", string(params.Cursor)).
		Str("anchor_cursor", string(makePaginationCursor(anchorMsgCursor))).
		Str("used_cursor", string(makePaginationCursor(cursor))).
		Str("response_cursor", string(makePaginationCursor(resp.Cursor))).
		Int("message_count", len(resp.Messages)).
		Int64("total_messages", resp.TotalMessages).
		Bool("forward", params.Forward).
		Msg("Google Messages fetch response")
	slices.Reverse(resp.Messages)
	fetchResp := &bridgev2.FetchMessagesResponse{
		Messages:         make([]*bridgev2.BackfillMessage, 0, len(resp.Messages)),
		Forward:          cursor == nil,
		MarkRead:         false,
		ApproxTotalCount: int(resp.TotalMessages),
	}
	var lastRawMsg *gmproto.Message
	var reactionSyncMsgs []*gmproto.Message
	for i, msg := range resp.Messages {
		msgTS := time.UnixMicro(msg.Timestamp)
		log := zerolog.Ctx(ctx).With().Str("message_id", msg.MessageID).Time("message_ts", msgTS).Logger()
		if !params.Forward && cursor != nil && msgTS.UnixMilli() >= cursor.LastItemTimestamp {
			log.Debug().Int64("cursor_ms", cursor.LastItemTimestamp).Msg("Ignoring message newer than cursor")
			continue
		} else if anchorMsgID == msg.MessageID {
			log.Debug().Str("anchor_message_id", anchorMsgID).Msg("Ignoring anchor message itself")
			if params.Forward && params.AnchorMessage != nil {
				reactionSyncMsgs = append(reactionSyncMsgs, msg)
			}
			continue
		} else if params.Forward && msgTS.Before(anchorTS) && !mayResolvePendingSend(msg, msgTS) {
			log.Debug().
				Time("anchor_ts", anchorTS).
				Str("anchor_message_id", anchorMsgID).
				Msg("Ignoring message older than anchor message")
			if len(msg.Reactions) > 0 {
				reactionSyncMsgs = append(reactionSyncMsgs, msg)
			}
			continue
		} else if latestMessageID != "" && latestMessageID == msg.MessageID && i == len(resp.Messages)-1 {
			log.Debug().Msg("Ignoring latest message in backfill, it will be bridged as a live event")
			continue
		}
		if params.Forward && params.AnchorMessage != nil && len(msg.Reactions) > 0 {
			reactionSyncMsgs = append(reactionSyncMsgs, msg)
		}
		ctx := log.WithContext(ctx)
		sender := gc.getEventSenderFromMessage(ctx, msg)
		intent, ok := params.Portal.GetIntentFor(ctx, sender, gc.UserLogin, bridgev2.RemoteEventBackfill)
		if !ok {
			continue
		}
		rawData, _ := proto.Marshal(msg)
		backfillMsg := &bridgev2.BackfillMessage{
			ConvertedMessage: gc.ConvertGoogleMessage(ctx, params.Portal, intent, &libgm.WrappedMessage{
				Message: msg,
				Data:    rawData,
			}, true),
			Sender:      sender,
			ID:          gc.MakeMessageID(msg.MessageID),
			TxnID:       networkid.TransactionID(msg.TmpID),
			Timestamp:   msgTS,
			StreamOrder: msg.Timestamp,
			Reactions:   (&ReactionSyncEvent{Message: msg, g: gc, ctx: ctx, convID: convID}).GetReactions().ToBackfill(),
		}
		fetchResp.Messages = append(fetchResp.Messages, backfillMsg)
		lastRawMsg = msg
	}
	gc.syncBackfillReactions(ctx, params.Portal, convID, reactionSyncMsgs)
	if len(fetchResp.Messages) == 0 {
		return fetchResp, nil
	}
	fetchResp.HasMore = true
	fetchResp.AggressiveDeduplication = true
	if params.Forward {
		gc.conversationMetaLock.Lock()
		meta := gc.conversationMeta[convID]
		if meta != nil && meta.readUpTo != "" {
			lastWrappedMsg := fetchResp.Messages[len(fetchResp.Messages)-1]
			fetchResp.MarkRead = !meta.unread || !meta.readUpToTS.Before(lastWrappedMsg.Timestamp) || meta.readUpTo == lastRawMsg.MessageID
		}
		gc.conversationMetaLock.Unlock()
	} else {
		fetchResp.Cursor = makePaginationCursor(resp.Cursor)
		if fetchResp.Cursor == "" && len(resp.Messages) > 0 {
			fetchResp.Cursor = makePaginationCursor(&gmproto.Cursor{
				LastItemID:        resp.Messages[0].MessageID,
				LastItemTimestamp: time.UnixMicro(resp.Messages[0].Timestamp).UnixMilli(),
			})
		}
	}
	return fetchResp, nil
}

func (gc *GMClient) syncBackfillReactions(ctx context.Context, portal *bridgev2.Portal, convID string, msgs []*gmproto.Message) {
	if portal.MXID == "" || len(msgs) == 0 {
		return
	}
	for _, msg := range msgs {
		if ctx.Err() != nil {
			return
		}
		if msg.MessageID == "" {
			continue
		}
		existing, err := gc.Main.br.DB.Message.GetFirstPartByID(ctx, portal.Receiver, gc.MakeMessageID(msg.MessageID))
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Str("message_id", msg.MessageID).Msg("Failed to check existing message for backfill reaction sync")
			continue
		} else if existing == nil || existing.HasFakeMXID() || existing.Room != portal.PortalKey ||
			time.UnixMicro(msg.Timestamp).Sub(existing.Timestamp).Abs() > DeleteAndResendThreshold {
			continue
		}
		evt := &ReactionSyncEvent{Message: msg, g: gc, ctx: ctx, convID: convID}
		log := evt.AddLogContext(zerolog.Ctx(ctx).With().Str("subaction", "backfill reaction sync")).Logger()
		//lint:ignore SA1019 -
		portal.Internal().HandleRemoteReactionSync(log.WithContext(ctx), gc.UserLogin, evt)
	}
}
