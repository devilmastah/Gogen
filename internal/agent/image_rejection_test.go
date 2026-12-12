package agent

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/openai/openai-go/v3"

	"gogen/internal/llm"
)

// unsupportedImageError is the refusal a gateway returns when an attached image
// is not decodable. It names the image in the message, which is what the
// classifier keys on, and it is a payload refusal (400) rather than an auth or
// routing failure.
func unsupportedImageError() error {
	return &openai.Error{
		StatusCode: http.StatusBadRequest,
		Type:       "invalid_request_error",
		Param:      "messages",
		Message: "Upstream request failed: [invalid_request_error] .messages[2].image[0]: " +
			"You have uploaded an unsupported image. Please make sure your image is valid and has one of " +
			"the following formats: webp, png, jpeg, and gif.",
	}
}

// imageRefusingProvider behaves like the gateway that bricked the session: it
// refuses EVERY request that carries an image, and serves a completion
// otherwise. Round 1 asks for read_image so the image enters the transcript the
// way it did in the field.
type imageRefusingProvider struct {
	mu       sync.Mutex
	carried  []bool // whether each request carried an image
	requests int
}

func messagesCarryImage(msgs []llm.Message) bool {
	for i := range msgs {
		if len(msgs[i].Images) > 0 {
			return true
		}
	}
	return false
}

func (p *imageRefusingProvider) GenerateResponseStream(_ context.Context, msgs []llm.Message, _ map[string]struct{}, _ []llm.Tool, _ *llm.StreamHandlers) (*llm.StreamResult, error) {
	carries := messagesCarryImage(msgs)
	p.mu.Lock()
	p.carried = append(p.carried, carries)
	p.requests++
	round := p.requests
	p.mu.Unlock()
	if carries {
		return nil, unsupportedImageError()
	}
	if round == 1 {
		return &llm.StreamResult{ToolCalls: []llm.ToolCall{{
			ID: "tc1", Name: "read_image", Args: map[string]any{"path": "pic.png"},
		}}}, nil
	}
	return &llm.StreamResult{Content: "done"}, nil
}

func (p *imageRefusingProvider) GenerateResponse(_ context.Context, _ []llm.Message, _ map[string]struct{}, _ []llm.Tool) (llm.Response, error) {
	return llm.Response{Content: "summary"}, nil
}

func (p *imageRefusingProvider) ModelContextLimit(_ context.Context) (int, error) {
	return 1000000, nil
}
func (p *imageRefusingProvider) SetThinkingLevel(string) {}
func (p *imageRefusingProvider) SetModel(string) error   { return nil }
func (p *imageRefusingProvider) ModelName() string       { return "test-model" }
func (p *imageRefusingProvider) ListModels(_ context.Context) ([]llm.ModelInfo, error) {
	return nil, nil
}

// TestTurnSurvivesProviderImageRejection is the regression test for the bricked
// session: round 1 attaches an image, round 2 is refused because of it. The
// turn must drop the attachment, retry, and complete — with the image gone from
// the transcript and replaced by a note the model can read.
//
// Before the fix the refusal aborted the turn and the attachment stayed in the
// transcript, so every later request re-uploaded it and failed identically: the
// conversation could never be used again.
func TestTurnSurvivesProviderImageRejection(t *testing.T) {
	dir := t.TempDir()
	writeTestImage(t, filepath.Join(dir, "pic.png"), mustDecodePNG(t))
	provider := &imageRefusingProvider{}
	a := NewAgent(provider, NewExecutor(dir), nil)

	out, err := a.StreamProcessInput(context.Background(), "look at pic.png", nil)
	if err != nil {
		t.Fatalf("turn failed after an image refusal: %v", err)
	}
	if out != "done" {
		t.Fatalf("out = %q, want done", out)
	}
	// Round 1 carries no image and asks for read_image; round 2 carries it
	// and is refused; round 3 runs after the purge.
	want := []bool{false, true, false}
	if len(provider.carried) != len(want) {
		t.Fatalf("requests = %d (%v), want %d (%v)", len(provider.carried), provider.carried, len(want), want)
	}
	for i := range want {
		if provider.carried[i] != want[i] {
			t.Fatalf("request %d carried image = %v, want %v (all: %v)", i+1, provider.carried[i], want[i], provider.carried)
		}
	}
	if got := countImages(a.Messages); got != 0 {
		t.Fatalf("images still in transcript = %d, want 0", got)
	}
	if a.sessionImages.Load() != 0 {
		t.Fatalf("session image budget = %d, want 0 after the purge", a.sessionImages.Load())
	}
	found := false
	for i := range a.Messages {
		if strings.Contains(a.Messages[i].Content, imageRejectionNote) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("no message explains the dropped image: %+v", a.Messages)
	}
}

// TestDropRejectedImages verifies the purge itself: every attachment goes, each
// carrier keeps a note, the token cache is invalidated, and the per-session
// image budget is re-derived so the slots are usable again.
func TestDropRejectedImages(t *testing.T) {
	dir := t.TempDir()
	a := NewAgent(nil, NewExecutor(dir), nil)
	img := llm.ImageInput{DataURL: "data:image/png;base64,AAAA"}
	a.Messages = []llm.Message{
		{Role: "user", Content: "[read_image] a.png", Images: []llm.ImageInput{img}},
		{Role: "assistant", Content: "ok"},
		{Role: "user", Content: "[read_image] b.png", Images: []llm.ImageInput{img, img}},
	}
	a.sessionImages.Store(3)

	if got := a.dropRejectedImages(); got != 3 {
		t.Fatalf("dropped = %d, want 3", got)
	}
	if got := countImages(a.Messages); got != 0 {
		t.Fatalf("images left = %d, want 0", got)
	}
	if a.sessionImages.Load() != 0 {
		t.Fatalf("session image budget = %d, want 0", a.sessionImages.Load())
	}
	if a.tokenCounts != nil {
		t.Fatal("token counts were not invalidated by the rewrite")
	}
	// Only the carriers of an image get the note; an image-free message is
	// left byte-identical.
	for _, i := range []int{0, 2} {
		if !strings.Contains(a.Messages[i].Content, imageRejectionNote) {
			t.Fatalf("message %d lost the note: %q", i, a.Messages[i].Content)
		}
	}
	if a.Messages[1].Content != "ok" {
		t.Fatalf("image-free message was rewritten: %q", a.Messages[1].Content)
	}
	if !strings.HasPrefix(a.Messages[0].Content, "[read_image] a.png") {
		t.Fatalf("the caption was replaced instead of annotated: %q", a.Messages[0].Content)
	}
	if got := a.dropRejectedImages(); got != 0 {
		t.Fatalf("second purge dropped %d, want 0", got)
	}
}

// TestHandleImageRejectionErrorBudget pins the recovery policy: exactly one
// purge-and-retry per turn, then an actionable terminal error.
func TestHandleImageRejectionErrorBudget(t *testing.T) {
	dir := t.TempDir()
	a := NewAgent(nil, NewExecutor(dir), nil)
	a.Messages = []llm.Message{{
		Role:    "user",
		Content: "[read_image] a.png",
		Images:  []llm.ImageInput{{DataURL: "data:image/png;base64,AAAA"}},
	}}

	retry, terminal := a.handleImageRejectionError(context.Background(), unsupportedImageError())
	if !retry || terminal != nil {
		t.Fatalf("first refusal: retry=%v terminal=%v, want true/nil", retry, terminal)
	}
	retry, terminal = a.handleImageRejectionError(context.Background(), unsupportedImageError())
	if retry {
		t.Fatal("second refusal retried again; the budget must stop it")
	}
	if terminal == nil || !strings.Contains(terminal.Error(), "fresh session") {
		t.Fatalf("terminal = %v, want an actionable fresh-session error", terminal)
	}
}

// TestHandleImageRejectionErrorLeavesOtherFailures verifies the recovery stays
// out of the way of unrelated failures (an image-less refusal, and a plain
// transport error): no retry, no purge, original error surfaced.
func TestHandleImageRejectionErrorLeavesOtherFailures(t *testing.T) {
	img := llm.ImageInput{DataURL: "data:image/png;base64,AAAA"}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "unrelated bad request", err: &openai.Error{
			StatusCode: http.StatusBadRequest,
			Message:    "unknown parameter reasoning_effort",
		}},
		{name: "transport error", err: errors.New("connection reset")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := NewAgent(nil, NewExecutor(t.TempDir()), nil)
			a.Messages = []llm.Message{{Role: "user", Content: "see", Images: []llm.ImageInput{img}}}
			retry, terminal := a.handleImageRejectionError(context.Background(), tc.err)
			if retry || terminal != nil {
				t.Fatalf("retry=%v terminal=%v, want false/nil", retry, terminal)
			}
			if countImages(a.Messages) != 1 {
				t.Fatal("the purge ran for an unrelated failure")
			}
		})
	}
}

// TestHandleImageRejectionErrorWithoutImages verifies a refusal that names an
// image the agent cannot remove must not spend the retry: nothing changed, so
// re-requesting the same conversation would fail the same way.
func TestHandleImageRejectionErrorWithoutImages(t *testing.T) {
	a := NewAgent(nil, NewExecutor(t.TempDir()), nil)
	a.Messages = []llm.Message{{Role: "user", Content: "text only"}}

	retry, terminal := a.handleImageRejectionError(context.Background(), unsupportedImageError())
	if retry || terminal != nil {
		t.Fatalf("retry=%v terminal=%v, want false/nil", retry, terminal)
	}
	if a.imageRejectRetries.Load() != 0 {
		t.Fatalf("retry budget spent = %d, want 0", a.imageRejectRetries.Load())
	}
}
