package llm

import (
	"errors"
	"net/http"
	"strings"

	"github.com/openai/openai-go/v3"
)

// imageRejectionMarkers are the phrasings providers use when they attribute a
// request refusal to an attached image rather than to the rest of the request.
// Matching is deliberately narrow: only a 4xx that NAMES an image counts, so an
// unrelated bad-request (an unknown parameter, a context overflow) keeps its
// existing handling instead of triggering an image purge that would throw away
// the user's screenshots for nothing.
var imageRejectionMarkers = []string{
	"unsupported image",
	"invalid image",
	"image is not",
	"image is too",
	"image format",
	"image_url",
	"image data",
	"valid image",
	"could not process image",
	"cannot process image",
	"failed to process image",
	"unable to process image",
	"error while processing image",
}

// IsImageRejectionError reports whether err is a provider refusal of an
// attached image: a status that attributes the refusal to the request payload
// (400, 413, 415, 422) whose body, message, or param also names an image.
//
// The distinction matters because a rejected attachment is recoverable and a
// rejected parameter is not. Chat completions is stateless, so an image in the
// transcript is re-uploaded on EVERY later request: once one is refused, the
// session stays unusable — every turn fails with the same error, and the user
// has no way to remove the offending message. Classifying the refusal lets the
// agent drop the attachment (a loss the model can be told about) and continue,
// instead of leaving the conversation dead.
//
// Statuses outside that set keep their existing handling: 401/403 say the
// credentials are wrong, 404 says the model is unknown, and 429 is a rate
// limit — none of them is a statement about the image, and purging the user's
// attachments over them would lose context without fixing anything.
func IsImageRejectionError(err error) bool {
	if err == nil {
		return false
	}
	var oerr *openai.Error
	if !errors.As(err, &oerr) {
		return false
	}
	switch oerr.StatusCode {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
	default:
		return false
	}
	// Read the parsed payload, not err.Error(): the SDK's text dereferences
	// Request/Response, which a wrapped error may not carry (the same reason
	// chatTemplateKwargsRejected reads these three fields).
	text := strings.ToLower(oerr.RawJSON() + "\n" + oerr.Message + "\n" + oerr.Param)
	for _, marker := range imageRejectionMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}
