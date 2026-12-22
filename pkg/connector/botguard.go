// mautrix-gmessages - A Matrix-Google Messages puppeting bridge.
// Copyright (C) 2026 Killian Lelong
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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
)

type botGuardMintRequest struct {
	Bindings map[string]string `json:"bindings"`
	FreshVM  bool              `json:"fresh_vm,omitzero"`
}

type botGuardMintResponse struct {
	Snapshot string            `json:"snapshot"`
	Headers  map[string]string `json:"headers"`
	Error    string            `json:"error"`
}

func (gc *GMConnector) botGuardMinter() libgm.BotGuardMinter {
	url := gc.Config.BotGuardMinterURL
	if url == "" {
		return nil
	}
	return func(ctx context.Context, bindings map[string]string, freshVM bool) (string, map[string]string, error) {
		body, err := json.Marshal(&botGuardMintRequest{Bindings: bindings, FreshVM: freshVM})
		if err != nil {
			return "", nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return "", nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", nil, err
		}
		defer resp.Body.Close()
		var parsed botGuardMintResponse
		if err = json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
			return "", nil, fmt.Errorf("failed to decode minter response (HTTP %d): %w", resp.StatusCode, err)
		} else if parsed.Error != "" {
			return "", nil, errors.New(parsed.Error)
		} else if resp.StatusCode != http.StatusOK {
			return "", nil, fmt.Errorf("minter returned HTTP %d", resp.StatusCode)
		}
		return parsed.Snapshot, parsed.Headers, nil
	}
}
