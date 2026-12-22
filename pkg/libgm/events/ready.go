package events

import (
	"errors"
	"fmt"
	"net/http"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

type ClientReady struct {
	SessionID     string
	Conversations []*gmproto.Conversation
}

type AuthTokenRefreshed struct{}

type CookiesUpdated struct{}

type GaiaLoggedOut struct{}

type NoDataReceived struct{}

type AccountChange struct {
	*gmproto.AccountChangeOrSomethingEvent
	IsFake bool
}

const tachyonErrorClass = "type.googleapis.com/google.internal.communications.instantmessaging.v1.TachyonError"

var ErrRequestedEntityNotFound = RequestError{
	Data: &gmproto.ErrorResponse{
		Type:    5,
		Message: "Requested entity was not found.",
		Class: []*gmproto.ErrorResponse_ErrorClass{{
			Class: tachyonErrorClass,
		}},
	},
}

var ErrInvalidCredentials = RequestError{
	Data: &gmproto.ErrorResponse{
		Type:    16,
		Message: "Request had invalid authentication credentials. Expected OAuth 2 access token, login cookie or other valid authentication credential. See https://developers.google.com/identity/sign-in/web/devconsole-project.",
	},
}

var ErrCallerNoPermission = RequestError{
	Data: &gmproto.ErrorResponse{
		Type:    7,
		Message: "The caller does not have permission",
	},
}

var ErrAttestationRequired = RequestError{
	Data: &gmproto.ErrorResponse{
		Type:    7,
		Message: "The caller does not have permission",
		Class: []*gmproto.ErrorResponse_ErrorClass{{
			Class:        tachyonErrorClass,
			TachyonError: &gmproto.ErrorResponse_TachyonError{Code: 49},
		}},
	},
}

type RequestError struct {
	Data *gmproto.ErrorResponse
	HTTP *HTTPError
}

func (re RequestError) Unwrap() error {
	if re.HTTP == nil {
		return nil
	}
	return *re.HTTP
}

func (re RequestError) Error() string {
	if re.HTTP == nil {
		return fmt.Sprintf("%d: %s", re.Data.Type, re.Data.Message)
	}
	return fmt.Sprintf("HTTP %d: %d: %s", re.HTTP.Resp.StatusCode, re.Data.Type, re.Data.Message)
}

func (re RequestError) Is(other error) bool {
	var otherRe RequestError
	if !errors.As(other, &otherRe) {
		return re.HTTP != nil && errors.Is(*re.HTTP, other)
	}
	if otherCode := otherRe.tachyonErrorCode(); otherCode != 0 {
		return otherRe.Data.GetType() == re.Data.GetType() && otherCode == re.tachyonErrorCode()
	}
	return otherRe.Data.GetType() == re.Data.GetType() &&
		otherRe.Data.GetMessage() == re.Data.GetMessage()
}

func (re RequestError) tachyonErrorCode() int64 {
	for _, class := range re.Data.GetClass() {
		if class.GetClass() == tachyonErrorClass {
			return class.GetTachyonError().GetCode()
		}
	}
	return 0
}

type HTTPError struct {
	Action string
	Resp   *http.Response
	Body   []byte
}

func (he HTTPError) Error() string {
	if he.Action == "" {
		return fmt.Sprintf("unexpected http %d", he.Resp.StatusCode)
	}
	return fmt.Sprintf("http %d while %s", he.Resp.StatusCode, he.Action)
}

type ListenFatalError struct {
	Error error
}

type ListenTemporaryError struct {
	Error error
}

type ListenRecovered struct{}

type PhoneNotResponding struct{}

type PhoneRespondingAgain struct{}

type PingFailed struct {
	Error      error
	ErrorCount int
}

type HackySetActiveMayFail struct{}
