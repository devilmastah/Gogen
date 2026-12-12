package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"gogen/internal/contextmgr"
	"gogen/internal/llm"
)

// readImageMaxBytes caps the raw file size read_image will attach. Base64
// inflates the payload ~33%, so a 3.5 MB raw file becomes a ~4.7 MB data URL
// — comfortably under the server's 5 MB user-attached-image cap
// (maxImageDataURLBytes in internal/server/ws_types.go), which the agent
// package deliberately does not import.
const readImageMaxBytes = 3_500_000

// maxSessionImages is the soft cap on images read_image may attach per
// session. Image bytes are the most expensive content in context: every
// subsequent API request resends all attached data URLs, so the cap keeps a
// session from filling its window with screenshots.
const maxSessionImages = 8

// imageFormatMIMEs maps the format names the stdlib image package reports to
// the MIME type attached to the data URL. Only formats with a registered
// decoder appear here (see the image_scale.go imports); webp and bmp have no
// stdlib decoder and are recognized by magic bytes alone.
var imageFormatMIMEs = map[string]string{
	"png":  "image/png",
	"jpeg": "image/jpeg",
	"gif":  "image/gif",
}

// handleReadImage validates an image file and attaches it to the session as
// a synthetic user message. The handler itself never touches the transcript:
// it validates, reads, and encodes the file, then records the image in the
// context-scoped image sink; the tool-round coordinator appends the user
// message after ALL tool messages of the round (see appendRoundImages) —
// never between them, which strict providers reject. The returned text is a
// short ack — the image itself travels in the user message.
func handleReadImage(ctx context.Context, a *Agent, args map[string]any) (string, error) {
	path, err := stringArg(args, "path")
	if err != nil {
		return "", err
	}
	detail, err := stringArgOptional(args, "detail")
	if err != nil {
		return "", err
	}
	switch detail {
	case "", "auto", "low", "high":
	default:
		return "", fmt.Errorf("invalid detail %q (use auto, low, or high)", detail)
	}

	secure, size, err := a.Executor.validateImageFile(path)
	if err != nil {
		return "", err
	}
	if size > readImageMaxBytes {
		return "", fmt.Errorf("image is %s (%d bytes); read_image supports files up to %s. Crop or resize it first",
			formatByteSize(size), size, formatByteSize(readImageMaxBytes))
	}

	data, err := os.ReadFile(secure)
	if err != nil {
		return "", err
	}
	mime := sniffImageMIME(data, secure)
	if mime == "" {
		return "", fmt.Errorf("%s is not a supported image (content detected as %q, extension %q); read_image accepts png, jpeg, gif, webp, and bmp, and the bytes must actually decode — a mislabelled or corrupt file has to be re-saved or converted first",
			path, http.DetectContentType(headBytes(data)), filepath.Ext(path))
	}
	if mime == "image/svg+xml" {
		return "", fmt.Errorf("SVG files are XML text, not raster images; use read_file to view the source instead")
	}

	sink := ImageSinkFromContext(ctx)
	if sink == nil {
		return "", fmt.Errorf("read_image: no image sink attached to this tool call (internal error)")
	}
	if !a.reserveImageSlot() {
		return "", fmt.Errorf("session image limit reached (%d images). Images are the most expensive content in context — attach only what the current task needs, or continue in a fresh session", maxSessionImages)
	}

	displayDetail := detail
	if displayDetail == "" {
		displayDetail = "auto"
	}
	original := llm.ImageInput{
		DataURL: "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data),
		Detail:  detail,
	}
	// Downscale before the image becomes part of the transcript: every
	// subsequent request re-uploads it, so the bytes attached here are paid
	// again on every round (see image_scale.go).
	attached := normalizeImage(original)
	attachedSize := formatByteSize(size)
	if attached.DataURL != original.DataURL {
		attachedSize = formatByteSize(int64(dataURLRawBytes(attached.DataURL)))
	}
	sink.Add(attached, contextmgr.ReadImagePrefix+fmt.Sprintf("%s — %s, %s", path, mime, attachedSize))
	if attached.DataURL != original.DataURL {
		return fmt.Sprintf("Image attached to context: %s (%s, %s downscaled from %s, detail=%s)",
			path, mime, attachedSize, formatByteSize(size), displayDetail), nil
	}
	return fmt.Sprintf("Image attached to context: %s (%s, %s, detail=%s)", path, mime, attachedSize, displayDetail), nil
}

// dataURLRawBytes returns the decoded payload size of a base64 data URL: every
// four encoded characters carry three bytes (padding included).
func dataURLRawBytes(url string) int {
	i := strings.IndexByte(url, ',')
	if i < 0 {
		return 0
	}
	return (len(url) - i - 1) / 4 * 3
}

// countImages returns the number of read_image attachments across msgs.
// Used to re-derive the per-session image budget whenever the message list
// is replaced or truncated wholesale (compaction, restore, fork, reset,
// rollback): attachments that survive keep counting, dropped ones release
// their slots. Without this the counter only ever grows.
func countImages(msgs []llm.Message) int32 {
	var n int32
	for i := range msgs {
		n += int32(len(msgs[i].Images))
	}
	return n
}

// imageRejectionNote replaces an attachment the provider refused. It stays in
// the transcript so the model knows a picture existed and that re-reading it
// would fail again, and so the user can see what was lost.
const imageRejectionNote = "[image dropped: the provider rejected it as unusable]"

// dropRejectedImages removes every image attachment from the transcript,
// leaves an inline note where each one was, and releases its slot in the
// per-session image budget. Returns the number of attachments dropped.
//
// This is the recovery for a provider that refuses an image (see
// llm.IsImageRejectionError). It has to mutate the transcript and not just the
// in-flight request: chat completions is stateless, so the attachment would
// otherwise be re-uploaded on every subsequent round and every turn of the
// session would fail with the same 4xx.
func (a *Agent) dropRejectedImages() int {
	// statsMu guards Messages mutation and the token counts derived from it
	// (the same discipline as capToolResultsForCompact).
	a.statsMu.Lock()
	defer a.statsMu.Unlock()
	dropped := 0
	for i := range a.Messages {
		if len(a.Messages[i].Images) == 0 {
			continue
		}
		dropped += len(a.Messages[i].Images)
		a.Messages[i].Images = nil
		if a.Messages[i].Content == "" {
			a.Messages[i].Content = imageRejectionNote
		} else {
			a.Messages[i].Content += " " + imageRejectionNote
		}
	}
	if dropped > 0 {
		// Counts are keyed by content fingerprint, so the rewrite makes the
		// cache stale; it is rebuilt on the next ContextStats.
		a.tokenCounts = nil
		// Attachments that no longer exist must not keep counting against
		// the budget, or a long session that hit one bad image could never
		// attach another.
		a.sessionImages.Store(countImages(a.Messages))
	}
	return dropped
}

// handleImageRejectionError recovers a turn the provider refused because an
// attached image is unusable, by dropping every attachment and letting the
// loop retry the round once. Returns (true, nil) when the caller should
// continue the loop.
//
// Returns (false, nil) when the error is not an image refusal or when there is
// no attachment left to drop: the caller then surfaces the original error
// untouched (dropping images cannot fix a refusal that is about something
// else, and claiming a retry would only burn a round trip).
//
// Returns (false, ctx.Err()) on cancellation — the user cancelled, and that is
// what the loop reports.
//
// Returns (false, terminal) when the budget is spent: a second refusal after
// the attachments were already removed means the request is being rejected for
// a reason the purge did not address, so the session gets an actionable error
// instead of an infinite retry.
func (a *Agent) handleImageRejectionError(ctx context.Context, err error) (retry bool, terminal error) {
	if !llm.IsImageRejectionError(err) {
		return false, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if a.imageRejectRetries.Load() >= 1 {
		return false, fmt.Errorf("the provider refused this session's images again after they were dropped; "+
			"start a fresh session and attach fewer pictures (%w)", err)
	}
	if dropped := a.dropRejectedImages(); dropped == 0 {
		// Nothing to purge: the refusal names an image but the request
		// carries none (an image nested inside a tool result, say). Retrying
		// would send the same request again.
		return false, nil
	}
	a.imageRejectRetries.Add(1)
	// Persist the purge: a restore must not resurrect the attachment and
	// brick the session again.
	a.FlushSession()
	return true, nil
}

// reserveImageSlot claims one slot of the per-session image budget
// (maxSessionImages). read_image handlers can run concurrently in parallel
// read-only batches, so the counter is atomic and the claim is a CAS loop.
func (a *Agent) reserveImageSlot() bool {
	for {
		cur := a.sessionImages.Load()
		if cur >= maxSessionImages {
			return false
		}
		if a.sessionImages.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// headBytes returns the first 512 bytes of data — the sniff window
// http.DetectContentType uses — or the whole slice when shorter.
func headBytes(data []byte) []byte {
	if len(data) > 512 {
		return data[:512]
	}
	return data
}

// sniffImageMIME determines the MIME type of an image file from its CONTENT.
// Returns "" for anything that is not a supported raster image.
//
// A decoder is the authority, because http.DetectContentType matches magic
// bytes only: a PNG signature followed by arbitrary bytes still sniffs as
// image/png. Trusting the file extension whenever sniffing was inconclusive
// made that worse — a headerless raw RGB dump named ".png" was attached as a
// PNG, the provider refused the entire request, and because the attachment
// stays in the transcript every later round re-uploaded it and failed the same
// way, leaving the session unusable. Bytes therefore become an attachment only
// once a header parser accepts them.
//
// SVG is the one extension-shaped case left: http.DetectContentType has no
// reliable SVG magic (it reports text/xml or text/plain), so the .svg
// extension turns a text-family detection into image/svg+xml — which the
// handler then rejects with a read_file hint.
func sniffImageMIME(data []byte, securePath string) string {
	if mime, ok := decodeImageMIME(data); ok {
		return mime
	}
	sniffed := http.DetectContentType(headBytes(data))
	switch sniffed {
	case "image/webp", "image/bmp":
		// Valid magic for a format no stdlib decoder covers: sniffing is as
		// far as this check can go.
		return sniffed
	case "image/png", "image/jpeg", "image/gif":
		// Signature matched but the header did not parse: corrupt,
		// truncated, or not really an image.
		return ""
	}
	if strings.ToLower(filepath.Ext(securePath)) == ".svg" && strings.HasPrefix(sniffed, "text/") {
		return "image/svg+xml"
	}
	return ""
}

// decodeImageMIME reports the MIME type of data when its image header parses
// with a registered stdlib decoder. DecodeConfig reads only the header, so
// this stays cheap for files up to readImageMaxBytes.
func decodeImageMIME(data []byte) (string, bool) {
	_, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", false
	}
	mime, ok := imageFormatMIMEs[format]
	return mime, ok
}

// validateImageFile checks that path resolves inside the workspace boundary
// and names a regular file, returning the secure absolute path and its size.
// Unlike validateAndCheckFile it does NOT reject binary content — images are
// exactly binary — and it returns no read header, because read_image
// attaches the raw bytes instead of rendering text.
func (e *Executor) validateImageFile(path string) (string, int64, error) {
	secure, err := e.SecurePath(path)
	if err != nil {
		return "", 0, err
	}
	info, err := os.Stat(secure)
	if err != nil {
		return "", 0, err
	}
	if info.IsDir() {
		return "", 0, fmt.Errorf("path is a directory; read_image needs a file path")
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("path is not a regular file")
	}
	return secure, info.Size(), nil
}
