package handlers

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/core/constants"
)

func TestInjectStickyKeyDistinguishesFirstUserMessagesAfterLongSystemPrompt(t *testing.T) {
	app := createTestApplication(t)
	app.Config.Proxy.StickySessions.KeySources = []string{"session_header", "prefix_hash"}
	app.Config.Proxy.StickySessions.PrefixHashBytes = 512

	system := strings.Repeat("Shared system instructions. ", 75)
	collectedKey := func(question, moreMessages string) string {
		payload := fmt.Sprintf(`{"model":"test","messages":[{"role":"system","content":%q},{"role":"user","content":%q}%s]}`,
			system, question, moreMessages)
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
		ctx, request, _ := app.injectStickyKey(request.Context(), request, "test")

		assert.Equal(t, "prefix_hash", constants.GetStickyKeySource(ctx))
		forwarded, err := io.ReadAll(request.Body)
		require.NoError(t, err)
		assert.Equal(t, payload, string(forwarded))
		return constants.GetStickyKey(ctx)
	}

	first := collectedKey("What is the forecast?", "")
	second := collectedKey("How do I find a restaurant?", "")
	followUp := collectedKey("What is the forecast?", fmt.Sprintf(`,{"role":"assistant","content":%q},{"role":"user","content":"What about tomorrow?"}`, strings.Repeat("x", 70*1024)))

	assert.NotEqual(t, first, second, "different first user messages need separate affinity keys")
	assert.Equal(t, first, followUp, "a later turn must reuse the first turn's affinity key")
}

func TestStickyKeyUsesSameOpeningForBufferedAndStreamedBodies(t *testing.T) {
	app := createTestApplication(t)
	app.Config.Proxy.StickySessions.KeySources = []string{"session_header", "prefix_hash"}
	app.Config.Proxy.StickySessions.PrefixHashBytes = 512
	opening := `{"messages":[{"role":"system","content":"` + strings.Repeat("a", 2000) + `"},{"content":"hello","role":"user"}`
	body := opening + `,{"role":"assistant","content":"` + strings.Repeat("x", 100000) + `"}]}`
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.ContentLength = -1
	ctx, r, _ := app.injectStickyKey(r.Context(), r, "test")
	buffered, _, _ := app.injectStickyKeyWithBody(t.Context(), r, "test", []byte(opening+`]} `))
	assert.Equal(t, constants.GetStickyKey(buffered), constants.GetStickyKey(ctx))
	require.NotEmpty(t, constants.GetStickyKey(ctx))
	forwarded, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	assert.Equal(t, body, string(forwarded))

	r = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.Header.Set(constants.HeaderXOllaSessionID, "conversation")
	original := r.Body
	ctx, r, _ = app.injectStickyKey(r.Context(), r, "test")
	assert.Equal(t, "session_header", constants.GetStickyKeySource(ctx))
	assert.Equal(t, original, r.Body)
}

func TestStickyKeyFindsMessagesAfterLargeBufferedSystemField(t *testing.T) {
	app := createTestApplication(t)
	app.Config.Proxy.StickySessions.KeySources = []string{"prefix_hash"}
	app.Config.Proxy.StickySessions.PrefixHashBytes = 512
	system := strings.Repeat("x", 70*1024)
	key := func(question string) string {
		body := fmt.Sprintf(`{"system":%q,"messages":[{"role":"user","content":%q}]}`, system, question)
		r := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		ctx, _, _ := app.injectStickyKeyWithBody(r.Context(), r, "test", []byte(body))
		require.Equal(t, "prefix_hash", constants.GetStickyKeySource(ctx))
		return constants.GetStickyKey(ctx)
	}

	assert.NotEqual(t, key("first question"), key("second question"))
}

func TestStickyKeyBoundsInspectionAndClosesBody(t *testing.T) {
	app := createTestApplication(t)
	app.Config.Proxy.StickySessions.KeySources = []string{"prefix_hash"}
	app.Config.Proxy.StickySessions.PrefixHashBytes = 512
	body := `{"messages":[{"role":"system","content":"` + strings.Repeat("x", 100000) + `"}]}`
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	reader := strings.NewReader(body)
	original := &stickyBody{Reader: reader}
	r.Body = original
	ctx, r, _ := app.injectStickyKey(r.Context(), r, "test")
	assert.Equal(t, "prefix_hash", constants.GetStickyKeySource(ctx))
	assert.Equal(t, len(body)-(64<<10), reader.Len())
	forwarded, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	assert.Equal(t, body, string(forwarded))
	require.NoError(t, r.Body.Close())
	assert.True(t, original.closed)
}

type stickyBody struct {
	io.Reader
	closed bool
}

func (b *stickyBody) Close() error {
	b.closed = true
	return nil
}
