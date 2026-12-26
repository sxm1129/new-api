package plugins_test

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	builtinplugins "github.com/QuantumNous/new-api/plugins"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Google long-running operations serialize proto3 defaults by omission: a
// still-running operation has no `done` key at all. Treating that as
// unrecognized would count every normal poll as a failure and fail the task
// at the poll-failure threshold while the video is still rendering.
func TestVeoParseTaskResultTreatsMissingDoneAsInProgress(t *testing.T) {
	cases := []struct {
		name       string
		body       map[string]any
		wantStatus string
	}{
		{
			name:       "running operation omits done",
			body:       map[string]any{"name": "operations/abc", "metadata": map[string]any{"@type": "x"}},
			wantStatus: "IN_PROGRESS",
		},
		{
			name:       "explicit done false",
			body:       map[string]any{"name": "operations/abc", "done": false},
			wantStatus: "IN_PROGRESS",
		},
		{
			name:       "body without operation name is unrecognized",
			body:       map[string]any{"foo": "bar"},
			wantStatus: "UNKNOWN",
		},
		{
			name:       "operation error is failure",
			body:       map[string]any{"name": "operations/abc", "done": true, "error": map[string]any{"message": "quota exceeded"}},
			wantStatus: "FAILURE",
		},
		{
			name:       "done with empty videos is failure",
			body:       map[string]any{"name": "operations/abc", "done": true, "response": map[string]any{"videos": []any{}}},
			wantStatus: "FAILURE",
		},
	}
	for _, key := range []string{"google", "vertex-ai"} {
		source, err := builtinplugins.Source(key)
		require.NoError(t, err)
		plugin, err := jsplugin.NewRegistry().RegisterFactory(source, jsplugin.Options{Key: key})
		require.NoError(t, err)
		for _, tc := range cases {
			t.Run(key+"/"+tc.name, func(t *testing.T) {
				value, err := plugin.Engine.Call(t.Context(), "parseTaskResult", map[string]any{}, tc.body)
				require.NoError(t, err)
				encoded, err := common.Marshal(value)
				require.NoError(t, err)
				var result map[string]any
				require.NoError(t, common.Unmarshal(encoded, &result))
				assert.Equal(t, tc.wantStatus, result["status"])
			})
		}
	}
}

func TestVertexAIParseTaskResultRequiresVideoArtifact(t *testing.T) {
	source, err := builtinplugins.Source("vertex-ai")
	require.NoError(t, err)
	plugin, err := jsplugin.NewRegistry().RegisterFactory(source, jsplugin.Options{Key: "vertex-ai"})
	require.NoError(t, err)

	cases := []struct {
		name       string
		ctx        map[string]any
		body       map[string]any
		wantStatus string
		wantReason string
		wantRemote string
	}{
		{
			name:       "done with empty videos array",
			ctx:        map[string]any{},
			body:       map[string]any{"name": "operations/abc", "done": true, "response": map[string]any{"videos": []any{}}},
			wantStatus: "FAILURE",
			wantReason: "video operation completed without a video",
		},
		{
			name:       "done with missing gcsUri and bytesBase64Encoded",
			ctx:        map[string]any{},
			body:       map[string]any{"name": "operations/abc", "done": true, "response": map[string]any{"videos": []any{map[string]any{"mimeType": "video/mp4", "gcsUri": "   ", "bytesBase64Encoded": ""}}}},
			wantStatus: "FAILURE",
			wantReason: "video operation completed without a video",
		},
		{
			name: "done with raiMediaFilteredReasons",
			ctx:  map[string]any{},
			body: map[string]any{"name": "operations/abc", "done": true, "response": map[string]any{
				"raiMediaFilteredCount":   1,
				"raiMediaFilteredReasons": []any{"prompt violated safety policy", "audio blocked"},
			}},
			wantStatus: "FAILURE",
			wantReason: "prompt violated safety policy; audio blocked",
		},
		{
			name:       "done with raiMediaFilteredCount only",
			ctx:        map[string]any{},
			body:       map[string]any{"name": "operations/abc", "done": true, "response": map[string]any{"raiMediaFilteredCount": 2}},
			wantStatus: "FAILURE",
			wantReason: "video operation filtered by RAI (2)",
		},
		{
			name:       "done with gcsUri succeeds",
			ctx:        map[string]any{},
			body:       map[string]any{"name": "operations/abc", "done": true, "response": map[string]any{"videos": []any{map[string]any{"gcsUri": "gs://bucket/out.mp4", "mimeType": "video/mp4"}}}},
			wantStatus: "SUCCESS",
			wantRemote: "gs://bucket/out.mp4",
		},
		{
			name:       "done with bytesBase64Encoded succeeds",
			ctx:        map[string]any{},
			body:       map[string]any{"name": "operations/abc", "done": true, "response": map[string]any{"videos": []any{map[string]any{"bytesBase64Encoded": "AAAA", "mimeType": "video/mp4"}}}},
			wantStatus: "SUCCESS",
		},
		{
			name:       "gateway redacted inline video with mimeType succeeds",
			ctx:        map[string]any{"upstream": map[string]any{"kind": "new_api"}},
			body:       map[string]any{"name": "operations/abc", "done": true, "response": map[string]any{"videos": []any{map[string]any{"mimeType": "video/mp4"}}}},
			wantStatus: "SUCCESS",
		},
		{
			name:       "gateway empty videos still fails",
			ctx:        map[string]any{"upstream": map[string]any{"kind": "new_api"}},
			body:       map[string]any{"name": "operations/abc", "done": true, "response": map[string]any{"videos": []any{}}},
			wantStatus: "FAILURE",
			wantReason: "video operation completed without a video",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			value, err := plugin.Engine.Call(t.Context(), "parseTaskResult", tc.ctx, tc.body)
			require.NoError(t, err)
			encoded, err := common.Marshal(value)
			require.NoError(t, err)
			var result map[string]any
			require.NoError(t, common.Unmarshal(encoded, &result))
			assert.Equal(t, tc.wantStatus, result["status"])
			if tc.wantReason != "" {
				assert.Equal(t, tc.wantReason, result["reason"])
			}
			if tc.wantRemote != "" {
				assert.Equal(t, tc.wantRemote, result["remoteUrl"])
			}
		})
	}
}
