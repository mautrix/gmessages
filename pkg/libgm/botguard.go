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
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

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

// BotGuardMinter creates a BotGuard snapshot over already-hashed bindings.
// freshVM asks for a new VM, which Messages for Web does when retrying after error 49.
// The returned headers are sent with the request so it matches the browser that minted the snapshot.
type BotGuardMinter func(ctx context.Context, bindings map[string]string, freshVM bool) (snapshot string, headers map[string]string, err error)

const botGuardMintTimeout = 15 * time.Second

func botGuardHash(value, salt string) string {
	hash := sha256.Sum256([]byte(value + salt))
	return hex.EncodeToString(hash[:])
}

func (c *Client) mintBotGuardToken(ctx context.Context, values map[string]string, isRetry bool) (*BotGuardToken, error) {
	salt := strings.ToUpper(uuid.NewString())
	bindings := make(map[string]string, len(values)+1)
	for key, value := range values {
		bindings[key] = botGuardHash(value, salt)
	}
	bindings["salt"] = botGuardHash("", salt)
	ctx, cancel := context.WithTimeout(ctx, botGuardMintTimeout)
	defer cancel()
	snapshot, headers, err := c.BotGuardMinter(ctx, bindings, isRetry)
	if err != nil {
		return nil, err
	} else if snapshot == "" {
		return nil, errors.New("minter returned an empty snapshot")
	}
	token := &gmproto.BotGuardToken{
		Snapshot:    snapshot,
		Salt:        []byte(salt),
		UnknownInt3: 1,
	}
	if isRetry {
		token.IsRetry = 1
	}
	return &BotGuardToken{Token: token, Headers: headers}, nil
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
