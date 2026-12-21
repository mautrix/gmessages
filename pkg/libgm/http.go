package libgm

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/pblite"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/util"
)

const ContentTypeProtobuf = "application/x-protobuf"
const ContentTypePBLite = "application/json+protobuf"

const ServerErrorMaxAttempts = 3
const ServerErrorRetryInterval = 1 * time.Second

func (c *Client) makeProtobufHTTPRequest(url string, data proto.Message, contentType string) (*http.Response, error) {
	ctx := c.Logger.WithContext(context.TODO())
	return c.makeProtobufHTTPRequestContext(ctx, url, data, contentType, false)
}

func (c *Client) makeProtobufHTTPRequestContext(ctx context.Context, url string, data proto.Message, contentType string, longPoll bool) (*http.Response, error) {
	return c.makeProtobufHTTPRequestFull(ctx, protobufHTTPRequest{
		URL:         url,
		Data:        data,
		ContentType: contentType,
		LongPoll:    longPoll,
	})
}

type protobufHTTPRequest struct {
	URL         string
	Data        proto.Message
	ContentType string
	LongPoll    bool
	Headers     map[string]string
}

func (c *Client) makeProtobufHTTPRequestFull(ctx context.Context, params protobufHTTPRequest) (*http.Response, error) {
	if c == nil {
		return nil, ErrClientIsNil
	}
	var body []byte
	var err error
	switch params.ContentType {
	case ContentTypeProtobuf:
		body, err = proto.Marshal(params.Data)
	case ContentTypePBLite:
		body, err = pblite.Marshal(params.Data)
	default:
		return nil, fmt.Errorf("unknown request content type %s", params.ContentType)
	}
	if err != nil {
		return nil, err
	}
	client := c.http
	if params.LongPoll {
		client = c.lphttp
	}
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, params.URL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		util.BuildRelayHeaders(req, params.ContentType, "*/*")
		for k, v := range params.Headers {
			if v != "" {
				req.Header.Set(k, v)
			} else {
				req.Header.Del(k)
			}
		}
		c.AuthData.AddCookiesToRequest(req)
		res, reqErr := client.Do(req)
		if reqErr != nil {
			return res, reqErr
		}
		c.updateCookies(res)
		if params.LongPoll || res.StatusCode < 500 || attempt >= ServerErrorMaxAttempts {
			return res, nil
		}
		retryIn := time.Duration(attempt) * ServerErrorRetryInterval
		zerolog.Ctx(ctx).Debug().
			Int("status_code", res.StatusCode).
			Str("url", params.URL).
			Int("attempt", attempt).
			Stringer("retry_in", retryIn).
			Msg("Server error from Google Messages, retrying in a while")
		_ = res.Body.Close()
		select {
		case <-time.After(retryIn):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *Client) updateCookies(resp *http.Response) {
	update := c.AuthData.UpdateCookiesFromResponse(resp)
	if !update.Changed {
		return
	}
	followedRedirect := resp.Request != nil && resp.Request.Response != nil
	if update.RemovedRequired || followedRedirect {
		c.Logger.Debug().
			Int("status_code", resp.StatusCode).
			Bool("removed_required", update.RemovedRequired).
			Bool("followed_redirect", followedRedirect).
			Msg("Not reporting cookie changes from a response that removed required cookies or was redirected")
		return
	}
	c.triggerEvent(&events.CookiesUpdated{})
}

func SAPISIDHash(origin, sapisid string) string {
	ts := time.Now().Unix()
	hash := sha1.Sum([]byte(fmt.Sprintf("%d %s %s", ts, sapisid, origin)))
	return fmt.Sprintf("SAPISIDHASH %d_%x", ts, hash[:])
}

func decodeProtoResp(body []byte, contentType string, into proto.Message) error {
	contentType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return fmt.Errorf("failed to parse content-type: %w", err)
	}
	switch contentType {
	case ContentTypeProtobuf:
		return proto.Unmarshal(body, into)
	case ContentTypePBLite, "text/plain":
		return pblite.Unmarshal(body, into)
	default:
		return fmt.Errorf("unknown content type %s in response", contentType)
	}
}

func typedHTTPResponse[T proto.Message](resp *http.Response, err error) (parsed T, retErr error) {
	if err != nil {
		retErr = err
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		retErr = fmt.Errorf("failed to read response body: %w", err)
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logEvt := zerolog.Ctx(resp.Request.Context()).Debug().
			Int("status_code", resp.StatusCode).
			Str("url", resp.Request.URL.String()).
			Str("response_body", base64.StdEncoding.EncodeToString(body))
		httpErr := events.HTTPError{Resp: resp, Body: body}
		retErr = httpErr
		errorResp := &gmproto.ErrorResponse{}
		errErr := decodeProtoResp(body, resp.Header.Get("Content-Type"), errorResp)
		if errErr != nil {
			basicResp := &gmproto.BasicErrorResponse{}
			if decodeProtoResp(body, resp.Header.Get("Content-Type"), basicResp) == nil {
				logEvt = logEvt.AnErr("error_details_parse_err", errErr)
				errorResp, errErr = &gmproto.ErrorResponse{Type: basicResp.Type, Message: basicResp.Message}, nil
			}
		}
		if errErr == nil && errorResp.Message != "" {
			logEvt = logEvt.Any("response_proto_err", errorResp)
			retErr = events.RequestError{
				HTTP: &httpErr,
				Data: errorResp,
			}
		} else {
			logEvt = logEvt.AnErr("proto_parse_err", errErr)
		}
		logEvt.Msg("HTTP request to Google Messages failed")
		return
	}
	parsed = parsed.ProtoReflect().New().Interface().(T)
	retErr = decodeProtoResp(body, resp.Header.Get("Content-Type"), parsed)
	successEvt := zerolog.Ctx(resp.Request.Context()).Trace()
	if successEvt.Enabled() {
		successEvt.
			Int("status_code", resp.StatusCode).
			Str("url", resp.Request.URL.String()).
			Bool("parsed_has_unknown_fields", len(parsed.ProtoReflect().GetUnknown()) > 0).
			Type("parsed_data_type", parsed).
			Msg("HTTP request to Google Messages succeeded")
	}
	return
}
