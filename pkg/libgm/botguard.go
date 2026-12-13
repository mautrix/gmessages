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

package libgm

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

//go:embed botguard.js
var BotGuardExtractJS string

type BotGuardToken struct {
	Headers map[string]string
	Token   *gmproto.BotGuardToken
}

type tokenFromJS struct {
	Token string `json:"token"`
	Salt  string `json:"salt"`
	Error string `json:"error"`

	SecCHUA         string `json:"sec_ch_ua"`
	SecCHUAMobile   string `json:"sec_ch_ua_mobile"`
	SecCHUAPlatform string `json:"sec_ch_ua_platform"`
	UserAgent       string `json:"user_agent"`
}

type BotGuardClientError struct {
	Message string
}

func (bge BotGuardClientError) Error() string {
	return fmt.Sprintf("webview failed to create BotGuard token: %s", bge.Message)
}

func ParseBotGuardToken(raw string) (*BotGuardToken, error) {
	if raw == "" {
		return nil, nil
	}
	var result tokenFromJS
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return nil, fmt.Errorf("failed to parse BotGuard token: %w", err)
	} else if result.Error != "" {
		return nil, BotGuardClientError{Message: result.Error}
	} else if result.Token == "" || result.Salt == "" {
		return nil, errors.New("BotGuard token is empty")
	}
	return &BotGuardToken{
		Token: &gmproto.BotGuardToken{
			Snapshot:    result.Token,
			Salt:        []byte(result.Salt),
			UnknownInt3: 1,
		},
		Headers: map[string]string{
			"User-Agent":         result.UserAgent,
			"Sec-Ch-Ua":          result.SecCHUA,
			"Sec-Ch-Ua-Mobile":   result.SecCHUAMobile,
			"Sec-Ch-Ua-Platform": result.SecCHUAPlatform,
		},
	}, nil
}

func (bgt *BotGuardToken) GetHeaders() map[string]string {
	if bgt == nil {
		return nil
	}
	return bgt.Headers
}

func (bgt *BotGuardToken) GetToken() *gmproto.BotGuardToken {
	if bgt == nil {
		return nil
	}
	return bgt.Token
}
