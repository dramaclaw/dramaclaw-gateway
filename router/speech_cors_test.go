package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpeechCORSPreflight(t *testing.T) {
	engine := gin.New()
	SetRelayRouter(engine)
	req := httptest.NewRequest(http.MethodOptions, "/v1/audio/speech", nil)
	req.Header.Set("Origin", "https://client.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "authorization,content-type,idempotency-key")
	out := httptest.NewRecorder()
	engine.ServeHTTP(out, req)

	require.Equal(t, http.StatusNoContent, out.Code)
	headers := out.Result().Header
	assert.Contains(t, []string{"*", req.Header.Get("Origin")}, headers.Get("Access-Control-Allow-Origin"))
	assert.Contains(t, headers.Get("Access-Control-Allow-Methods"), "POST")
	allowed := strings.Split(strings.ToLower(headers.Get("Access-Control-Allow-Headers")), ",")
	for i := range allowed {
		allowed[i] = strings.TrimSpace(allowed[i])
	}
	assert.Subset(t, allowed, []string{"authorization", "content-type", "idempotency-key"})
}
