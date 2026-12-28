package xunfei

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestXunfeiMakeRequestNon101AndStreamErrors(t *testing.T) {
	t.Run("non-101 handshake returns explicit error instead of nil deadlock", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		defer srv.Close()

		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		dataChan, stopChan, errChan, err := xunfeiMakeRequest(context.Background(), dto.GeneralOpenAIRequest{Model: "spark"}, "lite", wsURL, "app")
		require.Error(t, err)
		assert.ErrorIs(t, err, websocket.ErrBadHandshake)
		assert.Contains(t, err.Error(), "403")
		assert.Nil(t, dataChan)
		assert.Nil(t, stopChan)
		assert.Nil(t, errChan)
	})

	t.Run("socket close before status 2 reports error and false terminal", func(t *testing.T) {
		upgrader := websocket.Upgrader{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			_, _, _ = conn.ReadMessage()
			var partial XunfeiChatResponse
			partial.Payload.Choices.Status = 1
			partial.Payload.Choices.Text = []XunfeiChatResponseTextItem{{Content: "partial"}}
			_ = conn.WriteJSON(partial)
		}))
		defer srv.Close()

		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		dataChan, stopChan, errChan, err := xunfeiMakeRequest(ctx, dto.GeneralOpenAIRequest{Model: "spark"}, "lite", wsURL, "app")
		require.NoError(t, err)

		got := <-dataChan
		require.Len(t, got.Payload.Choices.Text, 1)
		assert.Equal(t, "partial", got.Payload.Choices.Text[0].Content)
		sawFinal := <-stopChan
		assert.False(t, sawFinal)
		select {
		case streamErr := <-errChan:
			require.Error(t, streamErr)
		default:
			t.Fatal("expected stream error when socket closed before status 2")
		}
	})
}
