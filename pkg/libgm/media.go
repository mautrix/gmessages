package libgm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/crypto"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/util"
)

type MediaType struct {
	Extension string
	Format    string
	Type      gmproto.MediaFormats
}

var MimeToMediaType = map[string]MediaType{
	"image/jpeg":     {Extension: "jpeg", Type: gmproto.MediaFormats_IMAGE_JPEG},
	"image/jpg":      {Extension: "jpg", Type: gmproto.MediaFormats_IMAGE_JPG},
	"image/png":      {Extension: "png", Type: gmproto.MediaFormats_IMAGE_PNG},
	"image/gif":      {Extension: "gif", Type: gmproto.MediaFormats_IMAGE_GIF},
	"image/wbmp":     {Extension: "wbmp", Type: gmproto.MediaFormats_IMAGE_WBMP},
	"image/bmp":      {Extension: "bmp", Type: gmproto.MediaFormats_IMAGE_X_MS_BMP},
	"image/x-ms-bmp": {Extension: "bmp", Type: gmproto.MediaFormats_IMAGE_X_MS_BMP},

	"video/mp4":        {Extension: "mp4", Type: gmproto.MediaFormats_VIDEO_MP4},
	"video/3gpp2":      {Extension: "3gpp2", Type: gmproto.MediaFormats_VIDEO_3G2},
	"video/3gpp":       {Extension: "3gpp", Type: gmproto.MediaFormats_VIDEO_3GPP},
	"video/webm":       {Extension: "webm", Type: gmproto.MediaFormats_VIDEO_WEBM},
	"video/x-matroska": {Extension: "mkv", Type: gmproto.MediaFormats_VIDEO_MKV},

	"audio/aac":      {Extension: "aac", Type: gmproto.MediaFormats_AUDIO_AAC},
	"audio/amr":      {Extension: "amr", Type: gmproto.MediaFormats_AUDIO_AMR},
	"audio/mp3":      {Extension: "mp3", Type: gmproto.MediaFormats_AUDIO_MP3},
	"audio/mpeg":     {Extension: "mpeg", Type: gmproto.MediaFormats_AUDIO_MPEG},
	"audio/mpg":      {Extension: "mpg", Type: gmproto.MediaFormats_AUDIO_MPG},
	"audio/mp4":      {Extension: "mp4", Type: gmproto.MediaFormats_AUDIO_MP4},
	"audio/mp4-latm": {Extension: "latm", Type: gmproto.MediaFormats_AUDIO_MP4_LATM},
	"audio/3gpp":     {Extension: "3gpp", Type: gmproto.MediaFormats_AUDIO_3GPP},
	"audio/ogg":      {Extension: "ogg", Type: gmproto.MediaFormats_AUDIO_OGG},

	"text/vcard":         {Extension: "vcard", Type: gmproto.MediaFormats_TEXT_VCARD},
	"application/pdf":    {Extension: "pdf", Type: gmproto.MediaFormats_APP_PDF},
	"text/plain":         {Extension: "txt", Type: gmproto.MediaFormats_APP_TXT},
	"text/html":          {Extension: "html", Type: gmproto.MediaFormats_APP_HTML},
	"application/msword": {Extension: "doc", Type: gmproto.MediaFormats_APP_DOC},
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   {Extension: "docx", Type: gmproto.MediaFormats_APP_DOCX},
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": {Extension: "pptx", Type: gmproto.MediaFormats_APP_PPTX},
	"application/vnd.ms-powerpoint":                                             {Extension: "ppt", Type: gmproto.MediaFormats_APP_PPT},
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         {Extension: "xlsx", Type: gmproto.MediaFormats_APP_XLSX},
	"application/vnd.ms-excel":                                                  {Extension: "xls", Type: gmproto.MediaFormats_APP_XLS},
	"application/vnd.android.package-archive":                                   {Extension: "apk", Type: gmproto.MediaFormats_APP_APK},
	"application/zip":          {Extension: "zip", Type: gmproto.MediaFormats_APP_ZIP},
	"application/java-archive": {Extension: "jar", Type: gmproto.MediaFormats_APP_JAR},
	"text/x-calendar":          {Extension: "vcs", Type: gmproto.MediaFormats_CAL_TEXT_VCALENDAR},
	"text/calendar":            {Extension: "ics", Type: gmproto.MediaFormats_CAL_TEXT_CALENDAR},

	"image":       {Type: gmproto.MediaFormats_IMAGE_UNSPECIFIED},
	"video":       {Type: gmproto.MediaFormats_VIDEO_UNSPECIFIED},
	"audio":       {Type: gmproto.MediaFormats_AUDIO_UNSPECIFIED},
	"application": {Type: gmproto.MediaFormats_APP_UNSPECIFIED},
	"text":        {Type: gmproto.MediaFormats_APP_TXT},
}

var FormatToMediaType = map[gmproto.MediaFormats]MediaType{
	gmproto.MediaFormats_CAL_TEXT_XVCALENDAR: MimeToMediaType["text/x-calendar"],
	gmproto.MediaFormats_CAL_APPLICATION_VCS: MimeToMediaType["text/x-calendar"],
	gmproto.MediaFormats_CAL_APPLICATION_ICS: MimeToMediaType["text/calendar"],
	//gmproto.MediaFormats_CAL_APPLICATION_HBSVCS: ???
}

func init() {
	for key, mediaType := range MimeToMediaType {
		if strings.ContainsRune(key, '/') {
			mediaType.Format = key
		}
		FormatToMediaType[mediaType.Type] = mediaType
	}
}

func (c *Client) UploadMedia(ctx context.Context, data []byte, fileName, mime string) (*gmproto.MediaContent, error) {
	mediaType := MimeToMediaType[mime]
	if mediaType.Type == 0 {
		mediaType = MimeToMediaType[strings.Split(mime, "/")[0]]
	}
	decryptionKey := crypto.GenerateKey(32)
	cryptor, err := crypto.NewAESGCMHelper(decryptionKey)
	if err != nil {
		return nil, err
	}
	encryptedBytes, err := cryptor.EncryptData(data)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt media: %w", err)
	}
	startUploadImage, err := c.StartUploadMedia(ctx, encryptedBytes, mime)
	if err != nil {
		return nil, fmt.Errorf("failed to start upload: %w", err)
	}
	upload, err := c.FinalizeUploadMedia(ctx, startUploadImage)
	if err != nil {
		return nil, fmt.Errorf("failed to finalize upload: %w", err)
	}
	return &gmproto.MediaContent{
		Format:        mediaType.Type,
		MediaID:       upload.MediaID,
		MediaName:     fileName,
		Size:          int64(len(data)),
		DecryptionKey: decryptionKey,
		MimeType:      mime,
	}, nil
}

type StartGoogleUpload struct {
	UploadID         string
	UploadURL        string
	UploadStatus     string
	ChunkGranularity int64
	ControlURL       string
	MimeType         string

	EncryptedMediaBytes []byte
}

type MediaUpload struct {
	MediaID     string
	MediaNumber int64
}

func isBase64Character(char byte) bool {
	return (char >= 'A' && char <= 'Z') || (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '+' || char == '/' || char == '='
}

func isStandardBase64(data []byte) bool {
	if len(data)%4 != 0 {
		return false
	}
	for _, char := range data {
		if !isBase64Character(char) {
			return false
		}
	}
	return true
}

func (c *Client) FinalizeUploadMedia(ctx context.Context, upload *StartGoogleUpload) (*MediaUpload, error) {
	encryptedImageSize := strconv.Itoa(len(upload.EncryptedMediaBytes))

	finalizeUploadHeaders := util.NewMediaUploadHeaders(encryptedImageSize, "upload, finalize", "0", upload.MimeType, "")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upload.UploadURL, bytes.NewBuffer(upload.EncryptedMediaBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to prepare request: %w", err)
	}
	req.Header = *finalizeUploadHeaders

	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer res.Body.Close()

	if res.StatusCode != 200 {
		return nil, events.HTTPError{Action: "finalizing media upload", Resp: res}
	}
	respData, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}
	if isStandardBase64(respData) {
		n, err := base64.StdEncoding.Decode(respData, respData)
		if err != nil {
			return nil, fmt.Errorf("failed to decode response: %w", err)
		}
		respData = respData[:n]
	}

	c.Logger.Debug().
		Str("upload_status", res.Header.Get("x-goog-upload-status")).
		Msg("Upload complete")

	mediaIDs := &gmproto.UploadMediaResponse{}
	err = proto.Unmarshal(respData, mediaIDs)
	if err != nil {
		c.Logger.Warn().
			Err(err).
			Str("upload_status", res.Header.Get("x-goog-upload-status")).
			Str("payload_shape", shape.Protowire(respData)).
			Msg("Failed to unmarshal media upload response")
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	if mediaIDs.Media == nil {
		c.Logger.Warn().
			Str("upload_status", res.Header.Get("x-goog-upload-status")).
			Ints32("set_fields", shape.ProtoFields(mediaIDs)).
			Str("payload_shape", shape.Protowire(respData)).
			Msg("Media upload response missing media field")
		return nil, fmt.Errorf("media upload response missing media field")
	}
	return &MediaUpload{
		MediaID:     mediaIDs.Media.MediaID,
		MediaNumber: mediaIDs.Media.MediaNumber,
	}, nil
}

func (c *Client) StartUploadMedia(ctx context.Context, encryptedImageBytes []byte, mime string) (*StartGoogleUpload, error) {
	encryptedImageSize := strconv.Itoa(len(encryptedImageBytes))

	startUploadHeaders := util.NewMediaUploadHeaders(encryptedImageSize, "start", "", mime, "resumable")
	startUploadPayload, err := c.buildStartUploadPayload()
	if err != nil {
		return nil, fmt.Errorf("failed to build payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, util.UploadMediaURL, bytes.NewBuffer([]byte(startUploadPayload)))
	if err != nil {
		return nil, fmt.Errorf("failed to prepare request: %w", err)
	}
	req.Header = *startUploadHeaders

	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	_ = res.Body.Close()

	if res.StatusCode != 200 {
		return nil, events.HTTPError{Action: "starting media upload", Resp: res}
	}

	chunkGranularity, err := strconv.Atoi(res.Header.Get("x-goog-upload-chunk-granularity"))
	if err != nil {
		c.Logger.Warn().
			Err(err).
			Strs("response_headers", shape.Keys(res.Header)).
			Msg("Failed to parse media upload chunk granularity")
		return nil, fmt.Errorf("failed to parse chunk granularity: %w", err)
	}

	uploadResponse := &StartGoogleUpload{
		UploadID:         res.Header.Get("x-guploader-uploadid"),
		UploadURL:        res.Header.Get("x-goog-upload-url"),
		UploadStatus:     res.Header.Get("x-goog-upload-status"),
		ChunkGranularity: int64(chunkGranularity),
		ControlURL:       res.Header.Get("x-goog-upload-control-url"),
		MimeType:         mime,

		EncryptedMediaBytes: encryptedImageBytes,
	}
	return uploadResponse, nil
}

func (c *Client) buildStartUploadPayload() (string, error) {
	protoData := &gmproto.StartMediaUploadRequest{
		AttachmentType: 1,
		AuthData: &gmproto.AuthMessage{
			RequestID:        uuid.NewString(),
			TachyonAuthToken: c.AuthData.TachyonAuthToken,
			Network:          c.AuthData.AuthNetwork(),
			ConfigVersion:    util.ConfigMessage,
		},
		Mobile: c.AuthData.Mobile,
	}

	protoDataBytes, err := proto.Marshal(protoData)
	if err != nil {
		return "", err
	}
	protoDataEncoded := base64.StdEncoding.EncodeToString(protoDataBytes)

	return protoDataEncoded, nil
}

func (c *Client) DownloadMedia(ctx context.Context, mediaID string, key []byte) (io.ReadCloser, int64, error) {
	if c == nil {
		return nil, -1, ErrClientIsNil
	}
	cryptor, err := crypto.NewAESGCMHelper(key)
	if err != nil {
		return nil, -1, err
	}
	downloadMetadata := &gmproto.DownloadAttachmentRequest{
		Info: &gmproto.AttachmentInfo{
			AttachmentID: mediaID,
			Encrypted:    true,
		},
		AuthData: &gmproto.AuthMessage{
			RequestID:        uuid.NewString(),
			TachyonAuthToken: c.AuthData.TachyonAuthToken,
			Network:          c.AuthData.AuthNetwork(),
			ConfigVersion:    util.ConfigMessage,
		},
	}
	downloadMetadataBytes, err := proto.Marshal(downloadMetadata)
	if err != nil {
		return nil, -1, fmt.Errorf("failed to marshal download request: %w", err)
	}
	downloadMetadataEncoded := base64.StdEncoding.EncodeToString(downloadMetadataBytes)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, util.UploadMediaURL, nil)
	if err != nil {
		return nil, -1, fmt.Errorf("failed to prepare request: %w", err)
	}
	util.BuildUploadHeaders(req, downloadMetadataEncoded)
	start := time.Now()
	res, err := c.http.Do(req)
	if err != nil {
		return nil, -1, fmt.Errorf("failed to send request: %w", err)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		_ = res.Body.Close()
		return nil, -1, events.HTTPError{Action: "downloading media", Resp: res}
	}
	if res.ContentLength <= 0 {
		return cryptor.DecryptStream(res.Body), -1, nil
	}
	capture := &headerCaptureReader{ReadCloser: res.Body}
	stream := cryptor.DecryptStream(capture)
	size, err := stream.DecryptedSize(res.ContentLength)
	if err != nil {
		_ = res.Body.Close()
		if logEvt := zerolog.Ctx(ctx).Warn(); logEvt.Enabled() {
			logEvt.
				Err(err).
				Int("status_code", res.StatusCode).
				Str("proto", res.Proto).
				Int64("content_length", res.ContentLength).
				Int("bytes_read", capture.n).
				Str("header_hex", hex.EncodeToString(capture.buf[:capture.n])).
				Str("content_type", res.Header.Get("Content-Type")).
				Str("content_encoding", res.Header.Get("Content-Encoding")).
				Strs("transfer_encoding", res.TransferEncoding).
				Str("content_range", res.Header.Get("Content-Range")).
				Str("server", res.Header.Get("Server")).
				Str("via", res.Header.Get("Via")).
				Str("x_goog_upload_status", res.Header.Get("X-Goog-Upload-Status")).
				Str("x_goog_hash", res.Header.Get("X-Goog-Hash")).
				Str("x_goog_stored_content_length", res.Header.Get("X-Goog-Stored-Content-Length")).
				Dur("elapsed", time.Since(start)).
				Msg("Failed to read media header from Google Messages")
		}
		return nil, -1, fmt.Errorf("failed to read media header: %w", err)
	}
	return stream, size, nil
}

type headerCaptureReader struct {
	io.ReadCloser
	buf [3]byte
	n   int
}

func (r *headerCaptureReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if r.n < len(r.buf) && n > 0 {
		r.n += copy(r.buf[r.n:], p[:n])
	}
	return n, err
}

func (c *Client) DownloadAvatar(ctx context.Context, url string) ([]byte, error) {
	if c == nil {
		return nil, ErrClientIsNil
	}
	return c.downloadPublicFile(ctx, url, "downloading avatar")
}

func (c *Client) downloadPublicFile(ctx context.Context, url, action string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	util.BuildRelayHeaders(req, "", "*/*")
	req.Header.Del("x-user-agent")
	req.Header.Del("x-goog-api-key")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, events.HTTPError{Action: action, Resp: resp}
	}
	return io.ReadAll(http.MaxBytesReader(nil, resp.Body, 5*1024*1024))
}
