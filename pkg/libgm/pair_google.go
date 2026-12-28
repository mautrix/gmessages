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
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/util/exerrors"
	"go.mau.fi/util/exmaps"
	"go.mau.fi/util/exslices"
	"go.mau.fi/util/exsync"
	"go.mau.fi/util/random"
	"golang.org/x/crypto/hkdf"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/util"
)

func isAndroidGaiaDeviceType(deviceType int32) bool {
	return deviceType == 1 || deviceType == 4
}

func (c *Client) handleGaiaPairingEvent(msg *IncomingRPCMessage) {
	c.Logger.Debug().Any("evt", msg.Gaia).Msg("Gaia event")
}

func (c *Client) baseSignInGaiaPayload() *gmproto.SignInGaiaRequest {
	return &gmproto.SignInGaiaRequest{
		AuthMessage: &gmproto.AuthMessage{
			RequestID:     uuid.NewString(),
			Network:       util.GoogleNetwork,
			ConfigVersion: util.ConfigMessage,
		},
		Inner: &gmproto.SignInGaiaRequest_Inner{
			DeviceID: &gmproto.SignInGaiaRequest_Inner_DeviceID{
				UnknownInt1: 3,
				DeviceID:    fmt.Sprintf("messages-web-%x", c.AuthData.SessionID[:]),
			},
		},
		Network: util.GoogleNetwork,
	}
}

func (c *Client) signInGaiaInitial(ctx context.Context) (*gmproto.SignInGaiaResponse, error) {
	payload := c.baseSignInGaiaPayload()
	payload.UnknownInt3 = 1
	return typedHTTPResponse[*gmproto.SignInGaiaResponse](
		c.makeProtobufHTTPRequestContext(ctx, util.SignInGaiaURL, payload, ContentTypePBLite, false),
	)
}

func (c *Client) signInGaiaGetToken(ctx context.Context, token *BotGuardToken) (*gmproto.SignInGaiaResponse, error) {
	pubKey, err := c.AuthData.RefreshKey.GetPublicKey()
	if err != nil {
		return nil, err
	}
	key, err := x509.MarshalPKIXPublicKey(pubKey)
	if err != nil {
		return nil, err
	}

	payload := c.baseSignInGaiaPayload()
	payload.Inner.RefreshKey = &gmproto.SignInGaiaRequest_Inner_RefreshKey{
		Key: key,
	}
	payload.Inner.BotGuardToken = token.GetToken()
	resp, err := typedHTTPResponse[*gmproto.SignInGaiaResponse](c.makeProtobufHTTPRequestFull(ctx, protobufHTTPRequest{
		URL:         util.SignInGaiaURL,
		Data:        payload,
		ContentType: ContentTypePBLite,
		Headers:     token.GetHeaders(),
	}))
	if err != nil {
		return nil, err
	}
	c.updateTachyonAuthToken(resp.GetTokenData())
	device := resp.GetDeviceData().GetDeviceWrapper().GetDevice()
	lowercaseDevice := proto.Clone(device).(*gmproto.Device)
	lowercaseDevice.SourceID = strings.ToLower(device.SourceID)
	c.AuthData.tokenLock.Lock()
	c.AuthData.Mobile = lowercaseDevice
	c.AuthData.Browser = device
	c.AuthData.tokenLock.Unlock()
	return resp, nil
}

type PairingSession struct {
	UUID          uuid.UUID
	Start         time.Time
	PairingKeyDSA *ecdh.PrivateKey
	DestRegDevice primaryDeviceID
	DestDeviceID  string
	LegacyPhoneID string
	ServerInit    *gmproto.GaiaPairingResponseContainer
	InitPayload   []byte
	FinishPayload []byte
	NextKey       []byte

	ended        atomic.Bool
	stopPollOnce sync.Once
	pollDone     <-chan struct{}
}

func NewPairingSession(destRegDevice primaryDeviceID) *PairingSession {
	return &PairingSession{
		UUID:          uuid.New(),
		Start:         time.Now(),
		PairingKeyDSA: exerrors.Must(ecdh.P256().GenerateKey(rand.Reader)),
		DestRegDevice: destRegDevice,
	}
}

func (ps *PairingSession) PreparePayloads() ([]byte, []byte, error) {
	pairingKey := ps.PairingKeyDSA.PublicKey().Bytes()
	pubKey := &gmproto.GenericPublicKey{
		Type: gmproto.PublicKeyType_EC_P256,
		PublicKey: &gmproto.GenericPublicKey_EcP256PublicKey{
			EcP256PublicKey: &gmproto.EcP256PublicKey{
				X: append([]byte{0}, pairingKey[1:33]...),
				Y: append([]byte{0}, pairingKey[33:]...),
			},
		},
	}

	finishPayload, err := proto.Marshal(&gmproto.Ukey2ClientFinished{
		PublicKey: pubKey,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal finish payload: %w", err)
	}
	finish, err := proto.Marshal(&gmproto.Ukey2Message{
		MessageType: gmproto.Ukey2Message_CLIENT_FINISH,
		MessageData: finishPayload,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal finish message: %w", err)
	}
	ps.FinishPayload = finish

	keyCommitment := sha512.Sum512(finish)
	initPayload, err := proto.Marshal(&gmproto.Ukey2ClientInit{
		Version: 1,
		Random:  random.Bytes(32),
		CipherCommitments: []*gmproto.Ukey2ClientInit_CipherCommitment{{
			HandshakeCipher: gmproto.Ukey2HandshakeCipher_P256_SHA512,
			Commitment:      keyCommitment[:],
		}},
		NextProtocol: "AES_256_CBC-HMAC_SHA256",
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal init payload: %w", err)
	}
	init, err := proto.Marshal(&gmproto.Ukey2Message{
		MessageType: gmproto.Ukey2Message_CLIENT_INIT,
		MessageData: initPayload,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal init message: %w", err)
	}
	ps.InitPayload = init
	return init, finish, nil
}

func doHKDF(key, salt, info []byte) []byte {
	h := hkdf.New(sha256.New, key, salt, info)
	out := make([]byte, 32)
	_, err := io.ReadFull(h, out)
	if err != nil {
		panic(err)
	}
	return out
}

var encryptionKeyInfo = []byte{130, 170, 85, 160, 211, 151, 248, 131, 70, 202, 28, 238, 141, 57, 9, 185, 95, 19, 250, 125, 235, 29, 74, 179, 131, 118, 184, 37, 109, 168, 85, 16}
var pairingEmojisV0 = []string{"😁", "😅", "🤣", "🫠", "🥰", "😇", "🤩", "😘", "😜", "🤗", "🤔", "🤐", "😴", "🥶", "🤯", "🤠", "🥳", "🥸", "😎", "🤓", "🧐", "🥹", "😭", "😱", "😖", "🥱", "😮‍💨", "🤡", "💩", "👻", "👽", "🤖", "😻", "💌", "💘", "💕", "❤", "💢", "💥", "💫", "💬", "🗯", "💤", "👋", "🙌", "🙏", "✍", "🦶", "👂", "🧠", "🦴", "👀", "🧑", "🧚", "🧍", "👣", "🐵", "🐶", "🐺", "🦊", "🦁", "🐯", "🦓", "🦄", "🐑", "🐮", "🐷", "🐿", "🐰", "🦇", "🐻", "🐨", "🐼", "🦥", "🐾", "🐔", "🐥", "🐦", "🕊", "🦆", "🦉", "🪶", "🦩", "🐸", "🐢", "🦎", "🐍", "🐳", "🐬", "🦭", "🐠", "🐡", "🦈", "🪸", "🐌", "🦋", "🐛", "🐝", "🐞", "🪱", "💐", "🌸", "🌹", "🌻", "🌱", "🌲", "🌴", "🌵", "🌾", "☘", "🍁", "🍂", "🍄", "🪺", "🍇", "🍈", "🍉", "🍋", "🍌", "🍍", "🍎", "🍐", "🍒", "🍓", "🥝", "🥥", "🥑", "🥕", "🌽", "🌶", "🫑", "🥦", "🥜", "🍞", "🥐", "🥨", "🧀", "🍗", "🍔", "🍟", "🍕", "🌭", "🌮", "🥗", "🥣", "🍿", "🦀", "🦑", "🍦", "🍩", "🍪", "🍫", "🍰", "🍬", "🍭", "☕", "🫖", "🍹", "🥤", "🧊", "🥢", "🍽", "🥄", "🧭", "🏔", "🌋", "🏕", "🏖", "🪵", "🏗", "🏡", "🏰", "🛝", "🚂", "🛵", "🛴", "🛼", "🚥", "⚓", "🛟", "⛵", "✈", "🚀", "🛸", "🧳", "⏰", "🌙", "🌡", "🌞", "🪐", "🌠", "🌧", "🌀", "🌈", "☂", "⚡", "❄", "⛄", "🔥", "🎇", "🧨", "✨", "🎈", "🎉", "🎁", "🏆", "🏅", "⚽", "⚾", "🏀", "🏐", "🏈", "🎾", "🎳", "🏓", "🥊", "⛳", "⛸", "🎯", "🪁", "🔮", "🎮", "🧩", "🧸", "🪩", "🖼", "🎨", "🧵", "🧶", "🦺", "🧣", "🧤", "🧦", "🎒", "🩴", "👟", "👑", "👒", "🎩", "🧢", "💎", "🔔", "🎤", "📻", "🎷", "🪗", "🎸", "🎺", "🎻", "🥁", "📺", "🔋", "💻", "💿", "☎", "🕯", "💡", "📖", "📚", "📬", "✏", "✒", "🖌", "🖍", "📝", "💼", "📋", "📌", "📎", "🔑", "🔧", "🧲", "🪜", "🧬", "🔭", "🩹", "🩺", "🪞", "🛋", "🪑", "🛁", "🧹", "🧺", "🔱", "🏁", "🐪", "🐘", "🦃", "🍞", "🍜", "🍠", "🚘", "🤿", "🃏", "👕", "📸", "🏷", "✂", "🧪", "🚪", "🧴", "🧻", "🪣", "🧽", "🚸"}
var pairingEmojisV1 []string

func init() {
	pairingEmojisAddedV1 := []string{"🍋‍🟩", "🐦‍🔥", "🐲", "🪅", "🦜", "🏺", "🗿", "🫐", "⛽", "🍱", "🥡", "🧋", "🍼", "📐"}
	pairingEmojisRemovedV1 := exsync.NewSetWithItems([]string{"💻", "🤗", "💬", "👋", "😁", "😎", "😇", "🥰", "🤓", "🤩"})

	pairingEmojisV1 = exslices.DeduplicateUnsorted(pairingEmojisV0)
	pairingEmojisV1 = append(pairingEmojisV1, pairingEmojisAddedV1...)
	pairingEmojisV1 = slices.DeleteFunc(pairingEmojisV1, func(s string) bool {
		return pairingEmojisRemovedV1.Has(s)
	})
}

const emojiSVGTemplate = "https://fonts.gstatic.com/s/e/notoemoji/latest/%s/emoji.svg"

func GetEmojiSVG(emoji string) string {
	x := []rune(emoji)
	hexes := make([]string, len(x))
	for i, r := range x {
		hexes[i] = strings.TrimLeft(strconv.FormatInt(int64(r), 16), "0")
	}
	return fmt.Sprintf(emojiSVGTemplate, strings.Join(hexes, "_"))
}

func (ps *PairingSession) ProcessServerInit(msg *gmproto.GaiaPairingResponseContainer) (string, error) {
	ps.ServerInit = msg
	var ukeyMessage gmproto.Ukey2Message
	err := proto.Unmarshal(msg.GetData(), &ukeyMessage)
	if err != nil {
		return "", fmt.Errorf("failed to unmarshal server init message: %w", err)
	} else if ukeyMessage.GetMessageType() != gmproto.Ukey2Message_SERVER_INIT {
		return "", fmt.Errorf("unexpected message type: %v", ukeyMessage.GetMessageType())
	}
	var serverInit gmproto.Ukey2ServerInit
	err = proto.Unmarshal(ukeyMessage.GetMessageData(), &serverInit)
	if err != nil {
		return "", fmt.Errorf("failed to unmarshal server init payload: %w", err)
	} else if serverInit.GetVersion() != 1 {
		return "", fmt.Errorf("unexpected server init version: %d", serverInit.GetVersion())
	} else if serverInit.GetHandshakeCipher() != gmproto.Ukey2HandshakeCipher_P256_SHA512 {
		return "", fmt.Errorf("unexpected handshake cipher: %v", serverInit.GetHandshakeCipher())
	} else if len(serverInit.GetRandom()) != 32 {
		return "", fmt.Errorf("unexpected random length %d", len(serverInit.GetRandom()))
	}
	serverKeyData := serverInit.GetPublicKey().GetEcP256PublicKey()
	x, y := serverKeyData.GetX(), serverKeyData.GetY()
	if len(x) == 33 {
		if x[0] != 0 {
			return "", fmt.Errorf("server key x coordinate has unexpected prefix: %d", x[0])
		}
		x = x[1:]
	}
	if len(y) == 33 {
		if y[0] != 0 {
			return "", fmt.Errorf("server key y coordinate has unexpected prefix: %d", y[0])
		}
		y = y[1:]
	}
	if len(x) > 32 || len(y) > 32 {
		return "", fmt.Errorf("invalid server key coordinate lengths: %d, %d", len(x), len(y))
	}
	serverKeyBytes := make([]byte, 65)
	serverKeyBytes[0] = 4
	copy(serverKeyBytes[33-len(x):33], x)
	copy(serverKeyBytes[65-len(y):], y)
	serverPairingKeyDH, err := ecdh.P256().NewPublicKey(serverKeyBytes)
	if err != nil {
		return "", fmt.Errorf("invalid server key: %w", err)
	}
	diffieHellman, err := ps.PairingKeyDSA.ECDH(serverPairingKeyDH)
	if err != nil {
		return "", fmt.Errorf("failed to calculate shared secret: %w", err)
	}
	sharedSecret := sha256.Sum256(diffieHellman)
	authInfo := append(ps.InitPayload, msg.GetData()...)
	ukeyV1Auth := doHKDF(sharedSecret[:], []byte("UKEY2 v1 auth"), authInfo)
	ps.NextKey = doHKDF(sharedSecret[:], []byte("UKEY2 v1 next"), authInfo)
	authNumber := binary.BigEndian.Uint32(ukeyV1Auth)
	var pairingEmoji string
	switch msg.GetConfirmedVerificationCodeVersion() {
	case 0:
		pairingEmoji = pairingEmojisV0[int(authNumber)%len(pairingEmojisV0)]
	case 1:
		pairingEmoji = pairingEmojisV1[int(authNumber)%len(pairingEmojisV1)]
	default:
		return "", fmt.Errorf("unsupported verification code version %d", msg.GetConfirmedVerificationCodeVersion())
	}
	return pairingEmoji, nil
}

var (
	ErrNoCookies          = errors.New("gaia pairing requires cookies")
	ErrNoDevicesFound     = errors.New("no devices found for gaia pairing")
	ErrIncorrectEmoji     = errors.New("user chose incorrect emoji on phone")
	ErrPairingCancelled   = errors.New("user cancelled pairing on phone")
	ErrPairingTimeout     = errors.New("pairing timed out")
	ErrPairingSuperseded  = errors.New("pairing was replaced by a newer pairing request")
	ErrPairingInitTimeout = errors.New("client init timed out")
	ErrHadMultipleDevices = errors.New("had multiple primary-looking devices")
	ErrPhoneNotFound      = errors.New("previously paired phone not found for gaia pairing")
	ErrPhoneInactive      = errors.New("phone hasn't been seen recently")
)

const GaiaInitTimeout = 20 * time.Second
const GaiaCancelTimeout = 5 * time.Second
const GaiaPhoneInactiveAfter = 48 * time.Hour

type primaryDeviceID struct {
	RegID      string
	UnknownInt uint64
	UnknownTS  uint64
	LastSeen   time.Time
}

func gaiaPrimaryDevices(ctx context.Context, sigResp *gmproto.SignInGaiaResponse) []*primaryDeviceID {
	// Don't log the whole object as it also contains the tachyon token
	zerolog.Ctx(ctx).Debug().
		Any("header", sigResp.Header).
		Str("maybe_browser_uuid", sigResp.MaybeBrowserUUID).
		Any("device_data", sigResp.DeviceData).
		Msg("Gaia devices response")
	unknownInts := make(map[string]uint64)
	for _, dev := range sigResp.GetDeviceData().GetUnknownItems2() {
		unknownInts[dev.GetDestOrSourceUUID()] = dev.GetUnknownBigInt7()
	}
	var primaryDevices []*primaryDeviceID
	seen := make(exmaps.Set[string])
	for _, dev := range sigResp.GetDeviceData().GetUnknownItems3() {
		regID := dev.GetDestOrSourceUUID()
		if regID == "" || !seen.Add(regID) {
			continue
		}
		if !isAndroidGaiaDeviceType(dev.GetUnknownInt3()) {
			continue
		}
		if item8 := dev.GetItem8(); item8 == nil || item8.GetUnknownInt1() == 0 {
			continue
		} else if item8.GetUnknownTimestamp() == 0 && unknownInts[regID] == 0 {
			continue
		}
		primaryDevices = append(primaryDevices, &primaryDeviceID{
			RegID:      regID,
			UnknownInt: unknownInts[regID],
			UnknownTS:  dev.GetItem8().GetUnknownTimestamp(),
			LastSeen:   time.UnixMicro(dev.GetUnknownTimestampMicroseconds()),
		})
	}
	for _, dev := range sigResp.GetDeviceData().GetUnknownItems2() {
		regID := dev.GetDestOrSourceUUID()
		if dev.GetUnknownInt4() != 1 || regID == "" || !seen.Add(regID) {
			continue
		}
		primaryDevices = append(primaryDevices, &primaryDeviceID{
			RegID:      regID,
			UnknownInt: dev.GetUnknownBigInt7(),
		})
	}
	return primaryDevices
}

func (c *Client) PairedPhoneRegistered(ctx context.Context) (bool, error) {
	if c == nil {
		return false, ErrClientIsNil
	} else if !c.AuthData.HasCookies() || c.AuthData.DestRegID == uuid.Nil {
		return true, nil
	}
	sigResp, err := c.signInGaiaInitial(ctx)
	if err != nil {
		return false, err
	}
	primaryDevices := gaiaPrimaryDevices(ctx, sigResp)
	if len(primaryDevices) == 0 {
		return true, nil
	}
	return slices.ContainsFunc(primaryDevices, func(pd *primaryDeviceID) bool {
		regID, err := uuid.Parse(pd.RegID)
		return (err == nil && regID == c.AuthData.DestRegID) ||
			(c.AuthData.DestPhoneID != 0 && pd.UnknownTS == c.AuthData.DestPhoneID)
	}), nil
}

func (c *Client) HasOtherGaiaPhone(ctx context.Context) (bool, error) {
	if c == nil {
		return false, ErrClientIsNil
	} else if c.AuthData.DestPhoneID == 0 || !c.AuthData.HasCookies() {
		return false, nil
	}
	sigResp, err := c.signInGaiaInitial(ctx)
	if err != nil {
		return false, err
	}
	primaryDevices := gaiaPrimaryDevices(ctx, sigResp)
	return slices.ContainsFunc(primaryDevices, func(pd *primaryDeviceID) bool {
		return pd.UnknownTS > c.AuthData.DestPhoneID
	}), nil
}

func (c *Client) StartGaiaPairing(ctx, bgCtx context.Context, token *BotGuardToken) (string, *PairingSession, error) {
	if c == nil {
		return "", nil, ErrClientIsNil
	}
	if !c.AuthData.HasCookies() {
		return "", nil, ErrNoCookies
	}
	sigResp, err := c.signInGaiaGetToken(ctx, token)
	if err != nil {
		return "", nil, fmt.Errorf("failed to prepare gaia pairing: %w", err)
	}
	primaryDevices := gaiaPrimaryDevices(ctx, sigResp)
	if len(primaryDevices) == 0 {
		return "", nil, ErrNoDevicesFound
	} else if len(primaryDevices) > 1 {
		// Sort by last seen time, newest first
		slices.SortFunc(primaryDevices, func(a, b *primaryDeviceID) int {
			return b.LastSeen.Compare(a.LastSeen)
		})
		zerolog.Ctx(ctx).Warn().
			Any("devices", primaryDevices).
			Int("hacky_device_switcher", c.GaiaHackyDeviceSwitcher).
			Msg("Found multiple primary-looking devices for gaia pairing")
	}
	var destRegDev *primaryDeviceID
	if c.AuthData.DestPhoneID != 0 {
		for _, pd := range primaryDevices {
			if pd.UnknownTS == c.AuthData.DestPhoneID {
				destRegDev = pd
				break
			}
		}
		if destRegDev == nil {
			var newest *primaryDeviceID
			for _, pd := range primaryDevices {
				if pd.UnknownTS > 0 && (newest == nil || pd.UnknownTS > newest.UnknownTS) {
					newest = pd
				}
			}
			if newest != nil &&
				newest.UnknownTS > c.AuthData.DestPhoneID &&
				(c.AuthData.DestPairedAt.IsZero() || newest.UnknownTS > uint64(c.AuthData.DestPairedAt.UnixMilli())) &&
				newest.LastSeen.Unix() > 0 &&
				time.Since(newest.LastSeen) <= GaiaPhoneInactiveAfter {
				zerolog.Ctx(ctx).Info().
					Uint64("old_phone_id", c.AuthData.DestPhoneID).
					Uint64("new_phone_id", newest.UnknownTS).
					Str("dest_reg_uuid", newest.RegID).
					Msg("Previously paired phone ID not found, pairing with newer primary device")
				destRegDev = newest
			} else {
				return "", nil, ErrPhoneNotFound
			}
		}
	} else {
		destRegDev = primaryDevices[c.GaiaHackyDeviceSwitcher%len(primaryDevices)]
	}
	zerolog.Ctx(ctx).Debug().
		Str("dest_reg_uuid", destRegDev.RegID).
		Uint64("dest_reg_unknown_int", destRegDev.UnknownInt).
		Uint64("dest_reg_unknown_ts", destRegDev.UnknownTS).
		Time("dest_reg_last_seen", destRegDev.LastSeen).
		Msg("Found UUID to use for gaia pairing")
	destRegUUID, err := uuid.Parse(destRegDev.RegID)
	if err != nil {
		return "", nil, fmt.Errorf("failed to parse destination UUID: %w", err)
	}
	c.AuthData.DestRegID = destRegUUID
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	c.gaiaFinishSent.Store(false)
	connected := make(chan struct{})
	pollDone := make(chan struct{})
	poll := c.beginLongPoll(bgCtx)
	go func() {
		defer close(pollDone)
		c.doLongPoll(poll, bgCtx, false, false, func(context.Context, *atomic.Bool) {
			close(connected)
		})
	}()
	select {
	case <-connected:
	case <-pollDone:
		return "", nil, fmt.Errorf("long polling stopped before connecting")
	case <-ctx.Done():
		c.closeLongPolling()
		<-pollDone
		return "", nil, ctx.Err()
	}
	c.sessionHandler.startAckInterval()
	ps := NewPairingSession(*destRegDev)
	ps.pollDone = pollDone
	started := false
	defer func() {
		if !started {
			c.stopPairingPoll(ctx, ps)
		}
	}()
	clientInit, _, err := ps.PreparePayloads()
	if err != nil {
		return "", nil, fmt.Errorf("failed to prepare pairing payloads: %w", err)
	}
	initCtx, cancel := context.WithTimeout(ctx, GaiaInitTimeout)
	serverInit, _, err := c.sendGaiaPairingMessage(initCtx, ps, gmproto.ActionType_CREATE_GAIA_PAIRING_CLIENT_INIT, clientInit)
	cancel()
	if err != nil {
		cancelErr := c.CancelGaiaPairing(ctx, ps)
		if cancelErr != nil {
			zerolog.Ctx(ctx).Warn().Err(cancelErr).Msg("Failed to send gaia pairing cancel request after init timeout")
		}
		if errors.Is(err, context.DeadlineExceeded) {
			err = ErrPairingInitTimeout
			if destRegDev.LastSeen.Unix() > 0 && time.Since(destRegDev.LastSeen) > GaiaPhoneInactiveAfter {
				err = fmt.Errorf("%w (%w)", ErrPairingInitTimeout, ErrPhoneInactive)
			} else if len(primaryDevices) > 1 {
				err = fmt.Errorf("%w (%w)", ErrPairingInitTimeout, ErrHadMultipleDevices)
			}
			return "", nil, err
		}
		return "", nil, fmt.Errorf("failed to send client init: %w", err)
	}
	zerolog.Ctx(ctx).Debug().
		Int32("key_derivation_version", serverInit.GetConfirmedKeyDerivationVersion()).
		Int32("verification_code_version", serverInit.GetConfirmedVerificationCodeVersion()).
		Msg("Received server init")
	pairingEmoji, err := ps.ProcessServerInit(serverInit)
	if err != nil {
		cancelErr := c.CancelGaiaPairing(ctx, ps)
		if cancelErr != nil {
			zerolog.Ctx(ctx).Warn().Err(cancelErr).Msg("Failed to send gaia pairing cancel request after error processing server init")
		}
		return "", nil, fmt.Errorf("error processing server init: %w", err)
	}
	started = true
	return pairingEmoji, ps, nil
}

func (c *Client) FinishGaiaPairing(ctx context.Context, ps *PairingSession) (string, error) {
	if c == nil {
		return "", ErrClientIsNil
	} else if ps == nil {
		return "", fmt.Errorf("pairing session is nil")
	} else if ps.ended.Load() {
		return "", ErrPairingCancelled
	}
	defer c.stopPairingPoll(ctx, ps)
	c.gaiaFinishSent.Store(true)
	finishResp, pairedAt, err := c.sendGaiaPairingMessage(ctx, ps, gmproto.ActionType_CREATE_GAIA_PAIRING_CLIENT_FINISHED, ps.FinishPayload)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			zerolog.Ctx(ctx).Debug().Msg("Sending gaia pairing cancel after context was canceled")
			cancelErr := c.CancelGaiaPairing(ctx, ps)
			if cancelErr != nil {
				zerolog.Ctx(ctx).Warn().Err(cancelErr).Msg("Failed to send gaia pairing cancel request after context was canceled")
			}
		}
		return "", fmt.Errorf("failed to send client finish: %w", err)
	}
	ps.ended.Store(true)
	c.stopPairingPoll(ctx, ps)
	if finishResp.GetFinishErrorType() != 0 {
		switch finishResp.GetFinishErrorCode() {
		case gmproto.GaiaPairingErrorCode_WRONG_VERIFICATION_CODE_SELECTED:
			return "", ErrIncorrectEmoji
		case gmproto.GaiaPairingErrorCode_USER_CANCELED_VERIFICATION:
			return "", ErrPairingCancelled
		case gmproto.GaiaPairingErrorCode_REQUEST_OUT_OF_DATE,
			gmproto.GaiaPairingErrorCode_REQUEST_NOT_RECEIVED_QUICKLY,
			gmproto.GaiaPairingErrorCode_VERIFICATION_TIMED_OUT:
			return "", fmt.Errorf("%w (code: %d/%d)", ErrPairingTimeout, finishResp.GetFinishErrorType(), finishResp.GetFinishErrorCode())
		case gmproto.GaiaPairingErrorCode_NOT_LATEST_ATTEMPT,
			gmproto.GaiaPairingErrorCode_NEW_REQUEST_WHILE_WAITING_FOR_VERIFICATION:
			return "", fmt.Errorf("%w (code: %d/%s)", ErrPairingSuperseded, finishResp.GetFinishErrorType(), finishResp.GetFinishErrorCode().String())
		case gmproto.GaiaPairingErrorCode_USER_DENIED_VERIFICATION_NOT_ME:
			return "", fmt.Errorf("%w (user chose 'this is not me' option)", ErrPairingCancelled)
		default:
			return "", fmt.Errorf("unknown error pairing: %d/%s", finishResp.GetFinishErrorType(), finishResp.GetFinishErrorCode().String())
		}
	}
	ukey2ClientKey := doHKDF(ps.NextKey, encryptionKeyInfo, []byte("client"))
	ukey2ServerKey := doHKDF(ps.NextKey, encryptionKeyInfo, []byte("server"))
	switch ps.ServerInit.GetConfirmedKeyDerivationVersion() {
	case 0:
		c.AuthData.RequestCrypto.AESKey = ukey2ClientKey
		c.AuthData.RequestCrypto.HMACKey = ukey2ServerKey
	case 1:
		concattedUkeys := make([]byte, 3*32)
		copy(concattedUkeys[0:32], encryptionKeyInfo)
		if byteHash(ukey2ClientKey) < byteHash(ukey2ServerKey) {
			copy(concattedUkeys[32:64], ukey2ClientKey)
			copy(concattedUkeys[64:96], ukey2ServerKey)
		} else {
			copy(concattedUkeys[32:64], ukey2ServerKey)
			copy(concattedUkeys[64:96], ukey2ClientKey)
		}
		concattedHash := sha256.Sum256(concattedUkeys)
		c.AuthData.RequestCrypto.AESKey = doHKDF(concattedHash[:], []byte("Ditto salt 1"), []byte("Ditto info 1"))
		c.AuthData.RequestCrypto.HMACKey = doHKDF(concattedHash[:], []byte("Ditto salt 2"), []byte("Ditto info 2"))
	default:
		return "", fmt.Errorf("unsupported key derivation version %d", ps.ServerInit.GetConfirmedKeyDerivationVersion())
	}
	c.AuthData.tokenLock.Lock()
	c.AuthData.PairingID = ps.UUID
	c.AuthData.DestPhoneID = ps.DestRegDevice.UnknownTS
	c.AuthData.DestPairedAt = pairedAt
	c.AuthData.tokenLock.Unlock()
	if rawFinishData := finishResp.GetUnknownBytes(); len(rawFinishData) > 0 {
		finishData, err := decryptGaiaFinishData(c.AuthData.RequestCrypto.AESKey, rawFinishData)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to decrypt gaia finish data")
		} else if deviceID := strings.ToLower(finishData.GetDeviceID()); deviceID != "" {
			ps.DestDeviceID = deviceID
			zerolog.Ctx(ctx).Debug().Str("dest_device_id", deviceID).Msg("Decrypted gaia finish device ID")
		}
	}
	ps.LegacyPhoneID = fmt.Sprintf("%s/%d", c.AuthData.Mobile.GetSourceID(), cmp.Or(ps.DestRegDevice.UnknownTS, ps.DestRegDevice.UnknownInt))
	if ps.DestDeviceID != "" {
		return fmt.Sprintf("%s/%s", c.AuthData.Mobile.GetSourceID(), ps.DestDeviceID), nil
	}
	return ps.LegacyPhoneID, nil
}

func decryptGaiaFinishData(aesKey, encrypted []byte) (*gmproto.GaiaPairingFinishData, error) {
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize AES-GCM: %w", err)
	}
	if len(encrypted) < gcm.NonceSize()+gcm.Overhead() {
		return nil, fmt.Errorf("encrypted finish data too short (%d bytes)", len(encrypted))
	}
	plaintext, err := gcm.Open(nil, encrypted[:gcm.NonceSize()], encrypted[gcm.NonceSize():], nil)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt finish data: %w", err)
	}
	var data gmproto.GaiaPairingFinishData
	err = proto.Unmarshal(plaintext, &data)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal finish data: %w", err)
	}
	return &data, nil
}

func byteHash(bytes []byte) (out int32) {
	out = 1
	for _, b := range bytes {
		out = 31*out + int32(int8(b))
	}
	return out
}

func (c *Client) CancelGaiaPairing(ctx context.Context, sess *PairingSession) error {
	if c == nil {
		return ErrClientIsNil
	} else if sess == nil || sess.ended.Swap(true) {
		return nil
	}
	defer c.stopPairingPoll(ctx, sess)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), GaiaCancelTimeout)
	defer cancel()
	return c.sessionHandler.sendMessageNoResponse(ctx, SendMessageParams{
		Action:      gmproto.ActionType_CANCEL_GAIA_PAIRING,
		RequestID:   sess.UUID.String(),
		DontEncrypt: true,
		CustomTTL:   (300 * time.Second).Microseconds(),
		MessageType: gmproto.MessageType_GAIA_2,
	})
}

func (c *Client) sendGaiaPairingMessage(ctx context.Context, sess *PairingSession, action gmproto.ActionType, msg []byte) (*gmproto.GaiaPairingResponseContainer, time.Time, error) {
	reqContainer := &gmproto.GaiaPairingRequestContainer{
		PairingAttemptID: sess.UUID.String(),
		BrowserDetails:   c.BrowserDetails,
		StartTimestamp:   sess.Start.UnixMilli(),
		Data:             msg,
	}
	msgType := gmproto.MessageType_GAIA_2
	if action == gmproto.ActionType_CREATE_GAIA_PAIRING_CLIENT_FINISHED {
		msgType = gmproto.MessageType_BUGLE_MESSAGE
		reqContainer.PrivateAPIConfirmation = "This is an undocumented API. Use or access of undocumented Google APIs without express authorization is prohibited per the Google API Terms of Service (https://developers.google.com/terms)."
	} else {
		reqContainer.ProposedVerificationCodeVersion = 1
		reqContainer.ProposedKeyDerivationVersion = 1
	}
	respCh, requestID, err := c.sessionHandler.sendAsyncMessageWithID(ctx, SendMessageParams{
		Action:      action,
		Data:        reqContainer,
		DontEncrypt: true,
		CustomTTL:   (300 * time.Second).Microseconds(),
		MessageType: msgType,
	})
	if err != nil {
		return nil, time.Time{}, err
	}
	select {
	case resp, ok := <-respCh:
		if !ok {
			return nil, time.Time{}, ErrConnectionClosed
		}
		var respDat gmproto.GaiaPairingResponseContainer
		err = proto.Unmarshal(resp.Message.UnencryptedData, &respDat)
		if err != nil {
			return nil, time.Time{}, err
		}
		respTime := time.Now()
		if se := resp.GetStartExecute(); se > 0 && se <= math.MaxInt64 {
			respTime = time.UnixMicro(int64(se))
		}
		return &respDat, respTime, nil
	case <-sess.pollDone:
		c.sessionHandler.cancelResponse(requestID, respCh)
		return nil, time.Time{}, ErrConnectionClosed
	case <-ctx.Done():
		c.sessionHandler.cancelResponse(requestID, respCh)
		return nil, time.Time{}, ctx.Err()
	}
}

func (c *Client) UnpairGaia(ctx context.Context) error {
	return c.sessionHandler.sendMessageNoResponse(ctx, SendMessageParams{
		Action: gmproto.ActionType_UNPAIR_GAIA_PAIRING,
		Data: &gmproto.RevokeGaiaPairingRequest{
			PairingAttemptID: c.AuthData.snapshot().pairingID.String(),
		},
	})
}

const (
	pairingAckFlushTimeout  = 10 * time.Second
	pairingPollCloseTimeout = 5 * time.Second
)

func (c *Client) stopPairingPoll(ctx context.Context, ps *PairingSession) {
	ps.stopPollOnce.Do(func() {
		c.closeLongPolling()
		if ps.pollDone != nil {
			waitCtx, cancelWait := context.WithTimeout(context.WithoutCancel(ctx), pairingPollCloseTimeout)
			select {
			case <-ps.pollDone:
			case <-waitCtx.Done():
			}
			cancelWait()
		}
		c.sessionHandler.cancelAllResponseWaiters()
		c.sessionHandler.stopAckInterval()
		ackCtx, cancelAck := context.WithTimeout(c.Logger.WithContext(context.WithoutCancel(ctx)), pairingAckFlushTimeout)
		defer cancelAck()
		c.sessionHandler.sendAckRequestContext(ackCtx)
	})
}
