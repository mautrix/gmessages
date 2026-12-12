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
	"net/http"
	"strings"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/util"
)

//go:embed botguard.js
var botGuardJS string

const botGuardRequestKeyFlag = "E7HgEf"

var ErrBotGuardConfigMissing = errors.New("config doesn't have the email or BotGuard request key")

func init() {
	for _, placeholder := range []string{"__WAA_API_KEY__", "__EMAIL__", "__REQUEST_KEY__"} {
		if strings.Count(botGuardJS, placeholder) != 1 {
			panic(fmt.Errorf("botguard.js must contain %s exactly once", placeholder))
		}
	}
}

func (c *Client) BotGuardExtractJS() (string, error) {
	email := c.Config.GetDeviceInfo().GetEmail()
	var requestKey string
	for _, flag := range c.Config.GetMoreFlags().GetWrappedFlags() {
		if flag.GetKey() == botGuardRequestKeyFlag {
			requestKey = flag.GetValue().GetStrVal()
			break
		}
	}
	if email == "" || requestKey == "" {
		return "", ErrBotGuardConfigMissing
	}
	emailJSON, _ := json.Marshal(email)
	requestKeyJSON, _ := json.Marshal(requestKey)
	return strings.NewReplacer(
		"__WAA_API_KEY__", util.WaaAPIKey,
		"__EMAIL__", string(emailJSON),
		"__REQUEST_KEY__", string(requestKeyJSON),
	).Replace(strings.TrimSpace(botGuardJS)), nil
}

type BotGuardToken struct {
	Token   *gmproto.BotGuardToken
	Headers http.Header
}

func ParseBotGuardToken(raw string) (*BotGuardToken, error) {
	var result struct {
		Token           string `json:"token"`
		Salt            string `json:"salt"`
		UserAgent       string `json:"user_agent"`
		SecCHUA         string `json:"sec_ch_ua"`
		SecCHUAMobile   string `json:"sec_ch_ua_mobile"`
		SecCHUAPlatform string `json:"sec_ch_ua_platform"`
		Error           string `json:"error"`
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return nil, fmt.Errorf("failed to parse BotGuard token: %w", err)
	} else if result.Error != "" {
		return nil, fmt.Errorf("webview failed to create BotGuard token: %s", result.Error)
	} else if result.Token == "" || result.Salt == "" || result.UserAgent == "" {
		return nil, errors.New("BotGuard token is incomplete")
	}
	return &BotGuardToken{
		Token: &gmproto.BotGuardToken{
			Snapshot:    result.Token,
			Salt:        []byte(result.Salt),
			UnknownInt3: 1,
			IsRetry:     1,
		},
		Headers: http.Header{
			"User-Agent":         {result.UserAgent},
			"Sec-Ch-Ua":          {result.SecCHUA},
			"Sec-Ch-Ua-Mobile":   {result.SecCHUAMobile},
			"Sec-Ch-Ua-Platform": {result.SecCHUAPlatform},
		},
	}, nil
}

func (bgt *BotGuardToken) GetToken() *gmproto.BotGuardToken {
	if bgt == nil {
		return nil
	}
	return bgt.Token
}

func (bgt *BotGuardToken) GetHeaders() http.Header {
	if bgt == nil {
		return nil
	}
	return bgt.Headers
}
