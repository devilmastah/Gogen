package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/openai/openai-go/v3"
)

// unsupportedImageRejection is the refusal observed from the gateway when an
// attached image was not a real image: the request fails before the turn
// starts, and every later request re-uploads the same attachment and fails
// identically.
const unsupportedImageRejection = `{"message":"Upstream request failed: [invalid_request_error] ` +
	`.messages[638].image[0]: You have uploaded an unsupported image. Please make sure your image is valid ` +
	`and has one of the following formats: webp, png, jpeg, and gif.","type":"invalid_request_error","param":"messages"}`

// TestIsImageRejectionError pins the classifier: only a 4xx that NAMES an image
// is a refusal the agent can recover by dropping the attachment. Every other
// client error must keep its existing handling — purging the user's pictures
// because the request was rejected for an unrelated reason would be a silent
// loss of context.
func TestIsImageRejectionError(t *testing.T) {
	t.Parallel()

	apiErr := func(status int, body string) error {
		var e openai.Error
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatalf("decode synthetic error body: %v", err)
		}
		e.StatusCode = status
		return &e
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{
			// The agent only sees the error AFTER the provider boundary has
			// wrapped it; if that wrapping ever stopped preserving the chain,
			// the recovery would silently never fire.
			name: "survives the provider wrapping",
			err: fmt.Errorf("stream error: %w",
				wrapContextWindowError(surfaceAPIError(apiErr(http.StatusBadRequest, unsupportedImageRejection)))),
			want: true,
		},
		{name: "non-api error", err: errors.New("unsupported image"), want: false},
		{
			name: "upstream 400 unsupported image",
			err:  apiErr(http.StatusBadRequest, unsupportedImageRejection),
			want: true,
		},
		{
			name: "422 invalid image",
			err:  apiErr(http.StatusUnprocessableEntity, `{"message":"invalid image: could not decode PNG"}`),
			want: true,
		},
		{
			name: "param attribute",
			err:  apiErr(http.StatusBadRequest, `{"param":"image_url","message":"unsupported value"}`),
			want: true,
		},
		{
			name: "400 unrelated parameter",
			err:  apiErr(http.StatusBadRequest, `{"message":"unknown parameter reasoning_effort"}`),
			want: false,
		},
		{
			name: "400 context length",
			err:  apiErr(http.StatusBadRequest, `{"message":"maximum context length is 8192 tokens"}`),
			want: false,
		},
		{
			name: "401 auth naming image",
			err:  apiErr(http.StatusUnauthorized, unsupportedImageRejection),
			want: false,
		},
		{
			name: "429 rate limit naming image",
			err:  apiErr(http.StatusTooManyRequests, unsupportedImageRejection),
			want: false,
		},
		{
			name: "500 server error naming image",
			err:  apiErr(http.StatusInternalServerError, unsupportedImageRejection),
			want: false,
		},
		{name: "404 unknown model", err: apiErr(http.StatusNotFound, `{"message":"model not found"}`), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := IsImageRejectionError(tc.err); got != tc.want {
				t.Fatalf("IsImageRejectionError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
