package zhipu

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type streamWriter struct {
	*httptest.ResponseRecorder
}

func (w *streamWriter) CloseNotify() <-chan bool {
	return make(chan bool, 1)
}

type errAfterReader struct {
	data []byte
	err  error
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		if r.err == nil {
			return 0, io.EOF
		}
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestZhipuStreamDisconnectAfterChunkBillsDeliveredText(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := &streamWriter{ResponseRecorder: httptest.NewRecorder()}
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "chatglm"}}
	info.SetEstimatePromptTokens(9)

	usage, apiErr := zhipuStreamHandler(c, info, &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(&errAfterReader{
			data: []byte("data:hello\n"),
			err:  io.ErrUnexpectedEOF,
		}),
	})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 9, usage.PromptTokens)
	assert.Greater(t, usage.CompletionTokens, 0)
	assert.Contains(t, recorder.Body.String(), "hello")
	assert.Contains(t, recorder.Body.String(), "error")
}
