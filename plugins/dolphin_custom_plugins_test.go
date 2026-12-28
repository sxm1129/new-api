package plugins

import (
	"bytes"
	"encoding/base64"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func callPluginMap(t *testing.T, plugin *jsplugin.LoadedPlugin, hook string, args ...any) map[string]any {
	t.Helper()
	value, err := plugin.Engine.Call(t.Context(), hook, args...)
	require.NoError(t, err, hook)
	encoded, err := common.Marshal(value)
	require.NoError(t, err, hook)
	var decoded map[string]any
	require.NoError(t, common.Unmarshal(encoded, &decoded), hook)
	return decoded
}

func executeDescriptorHTTP(t *testing.T, client *http.Client, descriptor map[string]any) (int, map[string]any) {
	t.Helper()
	method, _ := descriptor["method"].(string)
	if method == "" {
		method = http.MethodPost
	}
	targetURL, _ := descriptor["url"].(string)
	require.NotEmpty(t, targetURL)

	var bodyReader io.Reader
	if bodyVal, ok := descriptor["body"]; ok && bodyVal != nil {
		encoded, err := common.Marshal(bodyVal)
		require.NoError(t, err)
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, targetURL, bodyReader)
	require.NoError(t, err)
	if headers, ok := descriptor["headers"].(map[string]any); ok {
		for name, val := range headers {
			if text, ok := val.(string); ok {
				req.Header.Set(name, text)
			}
		}
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var decoded map[string]any
	if len(raw) > 0 {
		require.NoError(t, common.Unmarshal(raw, &decoded))
	}
	return resp.StatusCode, decoded
}

func TestDolphinCustomPluginsRegisterWithoutConflicts(t *testing.T) {
	generation := jsplugin.DefaultRegistry.Generation()
	require.NotNil(t, generation)

	seenModels := make(map[string]string)
	for _, key := range expectedKeys {
		existing, ok := generation.Get(key)
		require.True(t, ok, "built-in plugin %s missing", key)
		for _, modelName := range existing.Meta.Models {
			folded := strings.ToLower(modelName)
			if prev, exists := seenModels[folded]; exists {
				assert.Equal(t, prev, modelName, "existing case collision for model %q", modelName)
			}
			seenModels[folded] = modelName
		}
	}
	for _, key := range customMediaPluginKeys {
		t.Run(key, func(t *testing.T) {
			plugin, found := generation.Get(key)
			require.True(t, found, "custom plugin %s missing from DefaultRegistry", key)

			source, err := Source(key)
			require.NoError(t, err)
			compiled, err := jsplugin.CompilePlugin(source, jsplugin.Options{Key: key})
			require.NoError(t, err)
			require.NoError(t, jsplugin.PreflightRoutingConflict(generation, compiled))

			assert.True(t, plugin.Engine.HasExport("extractUsage"))
			assert.True(t, plugin.Engine.HasExport("extractUsageOnComplete"))
			require.NotEmpty(t, plugin.Meta.UsageSchema)
			for fieldName, field := range plugin.Meta.UsageSchema {
				assert.NotEmpty(t, field.Description, fieldName)
			}
			for _, modelName := range plugin.Meta.Models {
				assert.NotContains(t, modelName, "/", "canonical task model must not contain slash")
				folded := strings.ToLower(modelName)
				if prev, exists := seenModels[folded]; exists {
					assert.Equal(t, prev, modelName, "case collision for model %q", modelName)
				}
				seenModels[folded] = modelName
			}
			if len(plugin.Meta.Relay) > 0 {
				relayCfg := plugin.Meta.RelayConfig()
				require.NoError(t, relayCfg.Validate())
				for _, route := range plugin.Meta.Relay {
					for _, modelName := range route.Models {
						assert.NotContains(t, modelName, "/", "canonical relay model must not contain slash")
						folded := strings.ToLower(modelName)
						if prev, exists := seenModels[folded]; exists {
							assert.Equal(t, prev, modelName, "case collision for relay model %q", modelName)
						}
						seenModels[folded] = modelName
					}
				}
			}
		})
	}

	// h100-cluster relay-only models must never appear in task meta.models, and meta.baseUrl must not hardcode a raw IP.
	h100, found := generation.Get("h100-cluster")
	require.True(t, found)
	assert.Empty(t, h100.Meta.BaseURL, "h100-cluster must not hardcode a plaintext raw IP in meta.baseUrl")
	for _, relayOnly := range []string{"flux3", "minimax-h3-image", "indextts", "indextts-2.5", "voxcpm2"} {
		assert.False(t, slices.Contains(h100.Meta.Models, relayOnly), "h100-cluster task models must not include %s", relayOnly)
	}
	require.NotEmpty(t, h100.Meta.Relay)
	require.NotNil(t, h100.Meta.Relay[0].Auth)
	assert.Equal(t, "header", h100.Meta.Relay[0].Auth.Type)
	assert.Equal(t, "X-Api-Key", h100.Meta.Relay[0].Auth.Name)
	assert.Equal(t, "{api_key}", h100.Meta.Relay[0].Auth.Value)

	// Native routes are registered without exposing internal cluster names or colliding with alibaba.
	extractSubmit, ok := generation.LookupDeclaredRoute(http.MethodPost, "/v1/extract/html")
	require.True(t, ok)
	assert.Equal(t, "h100-cluster", extractSubmit.Plugin.Meta.Key)
	extractQuery, ok := generation.LookupDeclaredRoute(http.MethodGet, "/v1/extract/jobs/:task_id")
	require.True(t, ok)
	assert.Equal(t, "h100-cluster", extractQuery.Plugin.Meta.Key)

	threeDSubmit, ok := generation.LookupDeclaredRoute(http.MethodPost, "/v1/3d/generations")
	require.True(t, ok)
	assert.Equal(t, "dashscope-extra", threeDSubmit.Plugin.Meta.Key)
	threeDQuery, ok := generation.LookupDeclaredRoute(http.MethodGet, "/v1/3d/jobs/:task_id")
	require.True(t, ok)
	assert.Equal(t, "dashscope-extra", threeDQuery.Plugin.Meta.Key)

	aliTaskQuery, ok := generation.LookupDeclaredRoute(http.MethodGet, "/api/v1/tasks/:task_id")
	require.True(t, ok)
	assert.Equal(t, "alibaba", aliTaskQuery.Plugin.Meta.Key)
}

func TestDolphinImageSizeAndBillingQuality(t *testing.T) {
	for _, tc := range []struct{ key, model, size, quality, wantSize, wantQuality, tier string }{
		{"linkmodel", "gpt-image-2", "3840x2160", "", "3840x2160", "medium", "4K"},
		{"linkmodel", "gpt-image-2", "2160x3840", "", "2160x3840", "medium", "4K"},
		{"linkmodel", "gpt-image-2", "1536x1024", "", "1536x1024", "medium", "2K"},
		{"linkmodel", "gpt-image-2", "9:16", "", "720x1280", "medium", "1K"},
		{"linkmodel", "gpt-image-2", "3840x2160", "low", "3840x2160", "low", "4K"},
		{"linkmodel", "gpt-image-2", "3840x2160", "auto", "3840x2160", "medium", "4K"},
		{"linkmodel", "gpt-image-2.5-flare", "3840x2160", "", "1792x1008", "auto", "2K"},
		{"linkmodel", "gpt-image-2.5-flare", "3840x2160", "max", "1792x1008", "max", "2K"},
		{"linkmodel", "gpt-image-2.6-sunburst", "3839x2159", "", "3840x2160", "auto", "4K"},
		{"linkmodel", "gpt-image-2.6-sunburst", "3839x2159", "high", "3840x2160", "high", "4K"},
		{"linkmodel", "gpt-image-2", "4K", "low", "1024x1024", "low", "1K"},
		{"visionular", "gpt-image-2", "9:16", "", "720x1280", "auto", "1K"},
		{"visionular", "gpt-image-2", "1536x1024", "", "1536x1024", "auto", "2K"},
		{"visionular", "gpt-image-2", "2992x2000", "", "2992x2000", "auto", "2K"},
		{"visionular", "gpt-image-2", "3000x2000", "", "3008x2000", "auto", "4K"},
		{"visionular", "gpt-image-2", "2161x3839", "", "2160x3840", "auto", "4K"},
		{"visionular", "gpt-image-2", "3840x2160", "4K", "3840x2160", "high", "4K"},
		{"visionular", "gpt-image-2", "4K", "low", "1024x1024", "low", "1K"},
	} {
		label := tc.quality
		if label == "" {
			label = "omit"
		}
		t.Run(tc.key+"/"+tc.model+"/"+tc.size+"/"+label, func(t *testing.T) {
			plugin, found := jsplugin.DefaultRegistry.Generation().Get(tc.key)
			require.True(t, found)
			request := map[string]any{"prompt": "test", "size": tc.size}
			if tc.quality != "" {
				request["quality"] = tc.quality
			}
			ctx := map[string]any{"baseUrl": "https://example.test", "model": "alias", "upstreamModel": tc.model, "requestBody": request}
			facts := callPluginMap(t, plugin, "extractUsage", ctx)
			desc := callPluginMap(t, plugin, "buildSubmitRequest", ctx)
			body := desc["body"].(map[string]any)
			assert.Equal(t, tc.wantSize, body["size"])
			assert.Equal(t, tc.wantQuality, body["quality"])
			assert.Equal(t, tc.tier, facts["quality"])
			final := callPluginMap(t, plugin, "extractUsageOnComplete", ctx, map[string]any{}, map[string]any{"data": map[string]any{"output_images": []any{map[string]any{"url": "https://example.test/image"}}}})
			assert.Equal(t, map[string]any{"image_count": float64(1)}, final)
		})
	}
	linkmodelPlugin, found := jsplugin.DefaultRegistry.Generation().Get("linkmodel")
	require.True(t, found)
	resized := callPluginMap(t, linkmodelPlugin, "extractUsageOnComplete", map[string]any{}, map[string]any{}, map[string]any{
		"data": map[string]any{"output_images": []any{map[string]any{"url": "https://example.test/image", "size": "3840x2160"}}},
	})
	assert.Equal(t, float64(1), resized["image_count"])
	assert.Equal(t, "4K", resized["quality"])
	fromImages := callPluginMap(t, linkmodelPlugin, "extractUsageOnComplete", map[string]any{}, map[string]any{}, map[string]any{
		"data": map[string]any{"images": []any{map[string]any{"url": "https://example.test/image", "width": 2160, "height": 3840}}},
	})
	assert.Equal(t, "4K", fromImages["quality"])
	for _, key := range []string{"linkmodel", "visionular"} {
		plugin, found := jsplugin.DefaultRegistry.Generation().Get(key)
		require.True(t, found)
		_, err := plugin.Engine.Call(t.Context(), "extractUsage", map[string]any{
			"model": "gpt-image-2", "upstreamModel": "gpt-image-2",
			"requestBody": map[string]any{"prompt": "test", "size": "9007199254740993x1024"},
		})
		require.Error(t, err, "%s must reject a pixel size that cannot map to a 1K/2K/4K tier", key)
	}
}

func TestDolphinVideoResolutionContracts(t *testing.T) {
	for _, tc := range []struct{ key, model, estimate string }{
		{"shanhai-wan", "wan3.0-video", "1080P"}, {"qihu360-media", "wan3.0-video", "1080P"},
		{"qihu360-media", "MiniMax-H3", "768P"}, {"qihu360-media", "MiniMax-H3-Max", "768P"},
	} {
		t.Run(tc.key+"/"+tc.model, func(t *testing.T) {
			plugin, found := jsplugin.DefaultRegistry.Generation().Get(tc.key)
			require.True(t, found)
			request := map[string]any{"prompt": "test"}
			ctx := map[string]any{"baseUrl": "https://example.test", "model": tc.model, "upstreamModel": tc.model, "requestBody": request}
			for _, explicit := range []bool{false, true} {
				want := tc.estimate
				if explicit {
					if tc.model == "wan3.0-video" {
						want = "720P"
					}
					request["resolution"] = want
				}
				usage := callPluginMap(t, plugin, "extractUsage", ctx)
				require.Equal(t, want, usage["resolution"])
				root := callPluginMap(t, plugin, "buildSubmitRequest", ctx)["body"].(map[string]any)
				body := root
				if tc.key == "qihu360-media" {
					body, _ = body["extra_body"].(map[string]any)
					if tc.model == "wan3.0-video" {
						body, _ = body["parameters"].(map[string]any)
					}
				}
				if explicit || tc.model == "wan3.0-video" {
					assert.Equal(t, want, body["resolution"])
				} else {
					assert.NotContains(t, body, "resolution")
				}
				if tc.model == "wan3.0-video" {
					if tc.key == "shanhai-wan" {
						assert.Equal(t, "5", body["duration"])
					} else {
						assert.Equal(t, float64(5), root["duration"])
						assert.Equal(t, float64(5), body["duration"])
					}
				}
			}
			task := map[string]any{"model": tc.model}
			measured := callPluginMap(t, plugin, "extractUsageOnComplete", task, map[string]any{}, map[string]any{"data": map[string]any{"duration": 5, "usage": map[string]any{"SR": 480}}})
			if tc.model == "MiniMax-H3" {
				assert.NotContains(t, measured, "resolution")
			} else {
				assert.Equal(t, "480P", measured["resolution"])
			}
			conflicting := callPluginMap(t, plugin, "extractUsageOnComplete", task, map[string]any{}, map[string]any{"duration": 5, "resolution": tc.estimate, "usage": map[string]any{"SR": 480}})
			assert.NotContains(t, conflicting, "resolution")
			for _, invalid := range []map[string]any{{"SR": "720P"}, {"resolution": 720}, {"SR": 480.1}} {
				facts := callPluginMap(t, plugin, "extractUsageOnComplete", task, map[string]any{}, invalid)
				assert.NotContains(t, facts, "resolution")
			}
			if tc.model == "wan3.0-video" {
				sources := []string{"usage"}
				if tc.key == "shanhai-wan" {
					sources = append(sources, "metadata")
				} else {
					sources = append(sources, "extra_data")
				}
				for _, source := range sources {
					for _, nested := range []int{480, 720} {
						payload := map[string]any{
							source:                 map[string]any{"resolution": "480P"},
							"data":                 map[string]any{source: map[string]any{"SR": nested}},
							"input_video_duration": 0, "output_video_duration": 5,
						}
						facts := callPluginMap(t, plugin, "extractUsageOnComplete", task, map[string]any{}, payload)
						assert.Equal(t, float64(5), facts["seconds"])
						if nested == 480 {
							assert.Equal(t, "480P", facts["resolution"], source)
						} else {
							assert.NotContains(t, facts, "resolution", source)
						}
					}
				}
				request["parameters"] = map[string]any{"resolution": "1080P"}
				for _, hook := range []string{"buildSubmitRequest", "extractUsage"} {
					_, err := plugin.Engine.Call(t.Context(), hook, ctx)
					require.Error(t, err)
				}
			}
		})
	}
}

func TestLinkmodelPluginSubmitPollAndSettlement(t *testing.T) {
	plugin, found := jsplugin.DefaultRegistry.Generation().Get("linkmodel")
	require.True(t, found)

	var receivedSubmit map[string]any
	var receivedAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/images/generations":
			receivedAuth = r.Header.Get("Authorization")
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, common.Unmarshal(raw, &receivedSubmit))
			_, _ = w.Write([]byte(`{"code":0,"data":{"task_id":"lm_task_001"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/images/generations/lm_task_001":
			_, _ = w.Write([]byte(`{"code":0,"data":{"status":"succeeded","output_images":[{"url":"https://cdn.example/1.png"},{"url":""},{"b64_json":"QUJD"}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	submitCtx := map[string]any{
		"baseUrl":       server.URL,
		"apiKey":        "sk-linkmodel-test",
		"model":         "gemini-3-pro-image",
		"upstreamModel": "gemini-3-pro-image",
		"requestBody": map[string]any{
			"prompt":          "alpine sunrise",
			"size":            "16:9",
			"quality":         "2K",
			"n":               2,
			"image":           "https://cdn.example/ref.png",
			"response_format": "url",
		},
	}
	submitDesc := callPluginMap(t, plugin, "buildSubmitRequest", submitCtx)
	status, submitRespBody := executeDescriptorHTTP(t, server.Client(), submitDesc)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer sk-linkmodel-test", receivedAuth)
	assert.Equal(t, "16x9", receivedSubmit["size"])
	assert.Equal(t, "2K", receivedSubmit["quality"])
	assert.Equal(t, float64(2), receivedSubmit["max_images"])
	assert.Equal(t, []any{"https://cdn.example/ref.png"}, receivedSubmit["images"])
	_, hasRespFmt := receivedSubmit["response_format"]
	assert.False(t, hasRespFmt)

	parsedSubmit := callPluginMap(t, plugin, "parseSubmitResponse", submitCtx, map[string]any{"status": status, "body": submitRespBody})
	require.Equal(t, "lm_task_001", parsedSubmit["taskId"])

	queryCtx := map[string]any{
		"baseUrl": server.URL,
		"apiKey":  "sk-linkmodel-test",
		"taskId":  "lm_task_001",
	}
	queryDesc := callPluginMap(t, plugin, "buildQueryRequest", queryCtx)
	status, queryRespBody := executeDescriptorHTTP(t, server.Client(), queryDesc)
	require.Equal(t, http.StatusOK, status)

	result := callPluginMap(t, plugin, "parseTaskResult", queryCtx, queryRespBody)
	assert.Equal(t, "SUCCESS", result["status"])
	assert.Equal(t, "https://cdn.example/1.png", result["url"])

	settled := callPluginMap(t, plugin, "extractUsageOnComplete", map[string]any{"model": "gemini-3-pro-image"}, result, queryRespBody)
	assert.Equal(t, float64(1), settled["image_count"], "split url+b64_json entry bills once via max(urlCount, b64Count)")

	// Multiple URL entries bill by URL count; object-shaped data bills 1 when non-empty and {} when empty.
	multiSettled := callPluginMap(t, plugin, "extractUsageOnComplete", map[string]any{"model": "gemini-3-pro-image"}, result, map[string]any{
		"code": 0,
		"data": map[string]any{"output_images": []any{map[string]any{"url": "https://cdn.example/1.png"}, map[string]any{"url": "https://cdn.example/2.png"}}},
	})
	assert.Equal(t, float64(2), multiSettled["image_count"])

	objSettled := callPluginMap(t, plugin, "extractUsageOnComplete", map[string]any{"model": "gemini-3-pro-image"}, result, map[string]any{
		"code": 0,
		"data": map[string]any{"url": "https://cdn.example/single.png"},
	})
	assert.Equal(t, float64(1), objSettled["image_count"])

	// Missing/empty outputs must return {} to preserve reservation rather than settling to 0.
	emptySettled := callPluginMap(t, plugin, "extractUsageOnComplete", map[string]any{"model": "gemini-3-pro-image"}, result, map[string]any{
		"code": 0,
		"data": map[string]any{"output_images": []any{map[string]any{"url": ""}}},
	})
	assert.Empty(t, emptySettled)

	// Terminal succeeded status without output URL must return UNKNOWN (never IN_PROGRESS).
	missingURLRes := callPluginMap(t, plugin, "parseTaskResult", queryCtx, map[string]any{
		"code": 0,
		"data": map[string]any{"status": "succeeded", "output_images": []any{}},
	})
	assert.Equal(t, "UNKNOWN", missingURLRes["status"])
	assert.Contains(t, missingURLRes["reason"], "without output url")

	// gpt-image-2 rejects unknown quality and aligns size:"4k" with upstream quality:"high".
	_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
		"baseUrl":     server.URL,
		"apiKey":      "sk-linkmodel-test",
		"model":       "gpt-image-2",
		"requestBody": map[string]any{"prompt": "lamp", "quality": "ultra"},
	})
	require.Error(t, err)

	gpt4kCtx := map[string]any{
		"baseUrl":       server.URL,
		"apiKey":        "sk-linkmodel-test",
		"model":         "gpt-image-2",
		"upstreamModel": "gpt-image-2",
		"requestBody":   map[string]any{"prompt": "lamp", "size": "4k"},
	}
	gpt4kDesc := callPluginMap(t, plugin, "buildSubmitRequest", gpt4kCtx)
	assert.Equal(t, "high", gpt4kDesc["body"].(map[string]any)["quality"])
	gpt4kUsage := callPluginMap(t, plugin, "extractUsage", gpt4kCtx)
	assert.Equal(t, "1K", gpt4kUsage["quality"])

	// Multipart decode guards empty string numeric fields instead of converting "" -> 0.
	mpDecoded, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_image", "decodeRequest"}, map[string]any{
		"model": "gpt-image-2",
		"body": map[string]any{
			"kind":   "multipart",
			"fields": map[string][]string{"prompt": {"lamp"}, "n": {""}, "seed": {""}},
			"files":  []any{},
		},
	})
	require.NoError(t, err)
	mpBytes, err := common.Marshal(mpDecoded)
	require.NoError(t, err)
	var mpMap map[string]any
	require.NoError(t, common.Unmarshal(mpBytes, &mpMap))
	mpReqBody := mpMap["requestBody"].(map[string]any)
	assert.Equal(t, float64(1), mpReqBody["n"])
	_, hasEmptySeed := mpReqBody["seed"]
	assert.False(t, hasEmptySeed)

	_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_image", "decodeRequest"}, map[string]any{
		"model": "gpt-image-2",
		"body": map[string]any{
			"kind":   "multipart",
			"fields": map[string][]string{"prompt": {"lamp"}, "seed": {"abc"}},
			"files":  []any{},
		},
	})
	require.Error(t, err)

	// n > 128 must be rejected.
	_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
		"baseUrl":     server.URL,
		"apiKey":      "sk-linkmodel-test",
		"model":       "gemini-3-pro-image",
		"requestBody": map[string]any{"prompt": "overflow", "n": 129},
	})
	require.Error(t, err)
}

func TestVisionularPluginImageLifecycle(t *testing.T) {
	plugin, found := jsplugin.DefaultRegistry.Generation().Get("visionular")
	require.True(t, found)
	assert.False(t, slices.Contains(plugin.Meta.Models, "visionular-video"), "unused visionular-video must not be declared")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/image-generation":
			_, _ = w.Write([]byte(`{"code":0,"data":{"task_id":"vis_img_1"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/query/image-generation" && r.URL.Query().Get("task_id") == "vis_img_1":
			_, _ = w.Write([]byte(`{"code":0,"data":{"status":"succeeded","output_images":["https://cdn.example/vis.png"]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	imgSubmitCtx := map[string]any{
		"baseUrl":       server.URL,
		"apiKey":        "vk-test",
		"model":         "gemini-3-pro-image-preview",
		"upstreamModel": "gemini-3-pro-image-preview",
		"requestBody":   map[string]any{"prompt": "neon owl", "size": "1:1", "quality": "4K", "n": 1},
	}
	imgSubmitDesc := callPluginMap(t, plugin, "buildSubmitRequest", imgSubmitCtx)
	status, imgSubmitBody := executeDescriptorHTTP(t, server.Client(), imgSubmitDesc)
	require.Equal(t, http.StatusOK, status)
	imgParsed := callPluginMap(t, plugin, "parseSubmitResponse", imgSubmitCtx, map[string]any{"status": status, "body": imgSubmitBody})
	assert.Equal(t, "vis_img_1", imgParsed["taskId"])

	imgQueryCtx := map[string]any{"baseUrl": server.URL, "apiKey": "vk-test", "taskId": "vis_img_1"}
	status, imgQueryBody := executeDescriptorHTTP(t, server.Client(), callPluginMap(t, plugin, "buildQueryRequest", imgQueryCtx))
	require.Equal(t, http.StatusOK, status)
	imgResult := callPluginMap(t, plugin, "parseTaskResult", imgQueryCtx, imgQueryBody)
	assert.Equal(t, "SUCCESS", imgResult["status"])

	// Split image and object-shaped data follow Math.max(urlCount, b64Count).
	splitSettled := callPluginMap(t, plugin, "extractUsageOnComplete", map[string]any{"model": "gemini-3-pro-image-preview"}, imgResult, map[string]any{
		"code": 0,
		"data": map[string]any{"output_images": []any{map[string]any{"url": "https://cdn.example/vis.png"}, map[string]any{"url": ""}, map[string]any{"b64_json": "QUJD"}}},
	})
	assert.Equal(t, float64(1), splitSettled["image_count"])

	objSettled := callPluginMap(t, plugin, "extractUsageOnComplete", map[string]any{"model": "gemini-3-pro-image-preview"}, imgResult, map[string]any{
		"code": 0,
		"data": map[string]any{"b64_json": "QUJD"},
	})
	assert.Equal(t, float64(1), objSettled["image_count"])

	// Terminal succeeded status without output URL must return UNKNOWN.
	missingURL := callPluginMap(t, plugin, "parseTaskResult", imgQueryCtx, map[string]any{
		"code": 0,
		"data": map[string]any{"status": "succeeded", "output_images": []any{}},
	})
	assert.Equal(t, "UNKNOWN", missingURL["status"])
	assert.Contains(t, missingURL["reason"], "without output url")

	// gpt-image-2 rejects unknown quality and aligns size:"4k" with upstream quality:"high".
	_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
		"baseUrl":     server.URL,
		"apiKey":      "vk-test",
		"model":       "gpt-image-2",
		"requestBody": map[string]any{"prompt": "owl", "quality": "bogus"},
	})
	require.Error(t, err)

	gpt4kCtx := map[string]any{
		"baseUrl":       server.URL,
		"apiKey":        "vk-test",
		"model":         "gpt-image-2",
		"upstreamModel": "gpt-image-2",
		"requestBody":   map[string]any{"prompt": "owl", "size": "4k"},
	}
	gpt4kDesc := callPluginMap(t, plugin, "buildSubmitRequest", gpt4kCtx)
	assert.Equal(t, "high", gpt4kDesc["body"].(map[string]any)["quality"])
	gpt4kUsage := callPluginMap(t, plugin, "extractUsage", gpt4kCtx)
	assert.Equal(t, "1K", gpt4kUsage["quality"])

	// Multipart decode guards empty string numeric fields instead of converting "" -> 0.
	_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_image", "decodeRequest"}, map[string]any{
		"model": "gpt-image-2",
		"body": map[string]any{
			"kind":   "multipart",
			"fields": map[string][]string{"prompt": {"owl"}, "n": {""}, "seed": {""}},
			"files":  []any{},
		},
	})
	require.NoError(t, err)

	imgSchema, _ := plugin.Meta.UsageForModel("gemini-3-pro-image-preview")
	assert.Contains(t, imgSchema, "image_count")
	assert.NotContains(t, imgSchema, "seconds")
}

func TestQihu360VideoCompletionBilling(t *testing.T) {
	plugin, found := jsplugin.DefaultRegistry.Generation().Get("qihu360-media")
	require.True(t, found)
	task := map[string]any{
		"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
		"requestBody": map[string]any{"prompt": "harbor", "duration": -1},
	}
	reserve := callPluginMap(t, plugin, "extractUsage", task)
	require.Equal(t, float64(30), reserve["seconds"])
	expr := `u("resolution") == "720P" ? tier("720P",u("seconds")*0.1) : tier("1080P",u("seconds")*0.2)`
	snapshot := &billingexpr.BillingSnapshot{ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), ExprVersion: 1, QuotaPerUnit: 100, GroupRatio: 1, TaskUsageBilling: true}
	for _, field := range []string{"url", "video_url"} {
		body := map[string]any{"data": map[string]any{
			"status": "succeeded", field: "https://example.test/out.mp4",
			"extra_data": map[string]any{"input_video_duration": 0, "output_video_duration": 5, "SR": 720},
		}}
		status := callPluginMap(t, plugin, "parseTaskResult", task, body)
		require.Equal(t, "SUCCESS", status["status"])
		facts := callPluginMap(t, plugin, "extractUsageOnComplete", task, status, body)
		assert.Equal(t, map[string]any{"seconds": float64(5), "resolution": "720P"}, facts, field)
		usage := maps.Clone(reserve)
		maps.Copy(usage, facts)
		price, err := billingexpr.ComputeTieredQuotaWithRequest(snapshot, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: usage})
		require.NoError(t, err)
		assert.Equal(t, 50, price.ActualQuotaAfterGroup, field)
	}
}

func TestQihu360MediaPluginImageAndVideoContracts(t *testing.T) {
	plugin, found := jsplugin.DefaultRegistry.Generation().Get("qihu360-media")
	require.True(t, found)

	var lastImageBody map[string]any
	var lastVideoBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		switch {
		case r.Method == http.MethodPost && (r.URL.Path == "/v1/images/generations" || r.URL.Path == "/v1/images/edits"):
			require.NoError(t, common.Unmarshal(raw, &lastImageBody))
			_, _ = w.Write([]byte(`{"created":1700000000,"data":[{"url":"https://cdn.360.cn/out.png"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/videos/async_generations":
			require.NoError(t, common.Unmarshal(raw, &lastVideoBody))
			_, _ = w.Write([]byte(`{"data":{"id":"q360_vid_9"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/videos/async_generations/q360_vid_9":
			_, _ = w.Write([]byte(`{"data":{"id":"q360_vid_9","status":"succeeded","url":"https://cdn.360.cn/out.mp4","duration":6,"resolution":"768P"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// 1. gpt-image-2 sends explicit response_format:"" and style:"", quality:"auto", sync immediate completion.
	gptCtx := map[string]any{
		"baseUrl":       server.URL,
		"apiKey":        "k360-test",
		"model":         "gpt-image-2",
		"upstreamModel": "openai/gpt-image-2",
		"publicTaskId":  "pub_q360_gpt",
		"requestBody":   map[string]any{"prompt": "minimalist lamp", "size": "16:9"},
	}
	status, gptBody := executeDescriptorHTTP(t, server.Client(), callPluginMap(t, plugin, "buildSubmitRequest", gptCtx))
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "openai/gpt-image-2", lastImageBody["model"])
	assert.Equal(t, "", lastImageBody["response_format"])
	assert.Equal(t, "", lastImageBody["style"])
	assert.Equal(t, "auto", lastImageBody["quality"])
	assert.Equal(t, "1536x1024", lastImageBody["size"])

	gptParsed := callPluginMap(t, plugin, "parseSubmitResponse", gptCtx, map[string]any{"status": status, "body": gptBody})
	imm, ok := gptParsed["immediate"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "SUCCESS", imm["status"])
	assert.Equal(t, "https://cdn.360.cn/out.png", imm["url"])

	// 2. doubao-seedream-5.5 moves size into extra_body.size and routes single reference to extra_body.image.
	seedreamDesc := callPluginMap(t, plugin, "buildSubmitRequest", map[string]any{
		"baseUrl":       server.URL,
		"apiKey":        "k360-test",
		"model":         "doubao-seedream-5.5",
		"upstreamModel": "bytedance/doubao-seedream-5.5",
		"requestBody":   map[string]any{"prompt": "castle", "size": "2K", "image": "https://cdn.example/base.png"},
	})
	assert.Equal(t, server.URL+"/v1/images/edits", seedreamDesc["url"])
	seedreamBody, _ := seedreamDesc["body"].(map[string]any)
	_, hasTopSize := seedreamBody["size"]
	assert.False(t, hasTopSize)
	seedreamExtra, _ := seedreamBody["extra_body"].(map[string]any)
	assert.Equal(t, "2K", seedreamExtra["size"])
	assert.Equal(t, "https://cdn.example/base.png", seedreamExtra["image"])

	// 3. MiniMax-H3 reference mode sets extra_body.role="reference" and rejects asset://.
	h3Ctx := map[string]any{
		"baseUrl":       server.URL,
		"apiKey":        "k360-test",
		"model":         "MiniMax-H3",
		"upstreamModel": "minimax/MiniMax-H3",
		"requestBody": map[string]any{
			"prompt":           "dancer",
			"duration":         6,
			"resolution":       "768P",
			"ratio":            "16:9",
			"reference_images": []any{"https://cdn.example/ref.png"},
		},
	}
	status, h3SubmitResp := executeDescriptorHTTP(t, server.Client(), callPluginMap(t, plugin, "buildSubmitRequest", h3Ctx))
	require.Equal(t, http.StatusOK, status)
	h3Extra, _ := lastVideoBody["extra_body"].(map[string]any)
	assert.Equal(t, "reference", h3Extra["role"])
	assert.Equal(t, float64(6), h3Extra["duration"])
	assert.Equal(t, "768P", h3Extra["resolution"])
	h3Parsed := callPluginMap(t, plugin, "parseSubmitResponse", h3Ctx, map[string]any{"status": status, "body": h3SubmitResp})
	assert.Equal(t, "q360_vid_9", h3Parsed["taskId"])

	queryCtx := map[string]any{"baseUrl": server.URL, "apiKey": "k360-test", "taskId": "q360_vid_9"}
	status, pollBody := executeDescriptorHTTP(t, server.Client(), callPluginMap(t, plugin, "buildQueryRequest", queryCtx))
	require.Equal(t, http.StatusOK, status)
	pollRes := callPluginMap(t, plugin, "parseTaskResult", queryCtx, pollBody)
	assert.Equal(t, "SUCCESS", pollRes["status"])
	assert.Equal(t, "https://cdn.360.cn/out.mp4", pollRes["url"])

	_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
		"baseUrl":       server.URL,
		"apiKey":        "k360-test",
		"model":         "MiniMax-H3",
		"upstreamModel": "minimax/MiniMax-H3",
		"requestBody":   map[string]any{"prompt": "bad", "duration": 6, "resolution": "768P", "image": "asset://private-id"},
	})
	require.Error(t, err)

	// 4. wan3.0-video nests DashScope input & parameters inside extra_body.
	wanDesc := callPluginMap(t, plugin, "buildSubmitRequest", map[string]any{
		"baseUrl":       server.URL,
		"apiKey":        "k360-test",
		"model":         "wan3.0-video",
		"upstreamModel": "alibaba/wan3.0-video",
		"requestBody":   map[string]any{"prompt": "harbor", "duration": 5, "resolution": "1080p", "generate_audio": true},
	})
	wanBody, _ := wanDesc["body"].(map[string]any)
	wanExtra, _ := wanBody["extra_body"].(map[string]any)
	wanInput, _ := wanExtra["input"].(map[string]any)
	wanParams, _ := wanExtra["parameters"].(map[string]any)
	assert.Equal(t, "harbor", wanInput["prompt"])
	assert.Equal(t, "1080P", wanParams["resolution"])
	assert.Equal(t, true, wanParams["audio"])

	// 5. Unified gpt-image-2 quality.enum = ["1K","2K","4K"] and mapping + unknown quality rejection.
	gptSchema, _ := plugin.Meta.UsageForModel("gpt-image-2")
	assert.Equal(t, []string{"1K", "2K", "4K"}, gptSchema["quality"].Enum)
	for _, tc := range []struct {
		inputQ, wantUpQ, wantBillQ string
	}{
		{"", "auto", "1K"},
		{"auto", "auto", "1K"},
		{"low", "low", "1K"},
		{"medium", "medium", "1K"},
		{"1k", "medium", "1K"},
		{"high", "high", "2K"},
		{"hd", "high", "2K"},
		{"2k", "high", "2K"},
		{"4k", "high", "4K"},
		{"xhigh", "high", "4K"},
		{"max", "high", "4K"},
	} {
		reqBody := map[string]any{"prompt": "lamp"}
		if tc.inputQ != "" {
			reqBody["quality"] = tc.inputQ
		}
		ctx := map[string]any{
			"baseUrl": server.URL, "apiKey": "k360-test",
			"model": "gpt-image-2", "upstreamModel": "openai/gpt-image-2",
			"requestBody": reqBody,
		}
		desc := callPluginMap(t, plugin, "buildSubmitRequest", ctx)
		assert.Equal(t, tc.wantUpQ, desc["body"].(map[string]any)["quality"], tc.inputQ)
		usage := callPluginMap(t, plugin, "extractUsage", ctx)
		assert.Equal(t, tc.wantBillQ, usage["quality"], tc.inputQ)
	}
	_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
		"baseUrl": server.URL, "apiKey": "k360-test",
		"model": "gpt-image-2", "upstreamModel": "openai/gpt-image-2",
		"requestBody": map[string]any{"prompt": "lamp", "quality": "ultra"},
	})
	require.Error(t, err)

	// 6. Seedream 5.5 & 5.0-pro billing derives strictly from final outbound size (no extra_body.size bypass) and maps WxH.
	for _, modelName := range []string{"doubao-seedream-5.5", "doubao-seedream-5.0-pro"} {
		bypassCtx := map[string]any{
			"baseUrl": server.URL, "apiKey": "k360-test",
			"model": modelName, "upstreamModel": "bytedance/" + modelName,
			"requestBody": map[string]any{"prompt": "castle", "size": "1K", "quality": "1K", "extra_body": map[string]any{"size": "4K"}},
		}
		bypassUsage := callPluginMap(t, plugin, "extractUsage", bypassCtx)
		assert.Equal(t, "4K", bypassUsage["quality"], modelName+" extra_body.size=4K must not be undercut by outer 1K")
	}
	for _, tc := range []struct{ size, wantTier string }{
		{"4096x4096", "4K"},
		{"3072x2048", "4K"},
		{"2048x2048", "2K"},
		{"1537x1024", "2K"},
		{"1536x1536", "1K"},
		{"1024x1024", "1K"},
	} {
		wxhUsage := callPluginMap(t, plugin, "extractUsage", map[string]any{
			"model": "doubao-seedream-5.5", "upstreamModel": "bytedance/doubao-seedream-5.5",
			"requestBody": map[string]any{"prompt": "castle", "size": tc.size},
		})
		assert.Equal(t, tc.wantTier, wxhUsage["quality"], tc.size)
	}

	// 7. Image payload counting (split + object data) and upstreamModel lookup in extractUsageOnComplete.
	splitUsage := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "my-img-alias", "upstreamModel": "doubao-seedream-5.5"},
		map[string]any{},
		map[string]any{"data": []any{map[string]any{"url": "https://cdn.360.cn/1.png"}, map[string]any{"url": ""}, map[string]any{"b64_json": "QUJD"}}},
	)
	assert.Equal(t, float64(1), splitUsage["image_count"])

	objUsage := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "doubao-seedream-5.5", "upstreamModel": "bytedance/doubao-seedream-5.5"},
		map[string]any{},
		map[string]any{"data": map[string]any{"url": "https://cdn.360.cn/solo.png"}},
	)
	assert.Equal(t, float64(1), objUsage["image_count"])

	// Out-of-range observations leave the reservation intact instead of
	// turning an invalid count into a billable maximum.
	imageCtx := map[string]any{"baseUrl": "https://example.test", "model": "doubao-seedream-5.5", "upstreamModel": "bytedance/doubao-seedream-5.5", "requestBody": map[string]any{"n": 1, "prompt": "test"}}
	reserved := callPluginMap(t, plugin, "extractUsage", imageCtx)
	require.Equal(t, float64(1), reserved["image_count"])
	for _, tc := range []struct{ n, want int }{{0, 1}, {128, 128}, {129, 1}} {
		data := []any{map[string]any{"revised_prompt": "no payload"}}
		for range tc.n {
			data = append(data, map[string]any{"url": "https://example.test/image"})
		}
		measured := callPluginMap(t, plugin, "extractUsageOnComplete", imageCtx, map[string]any{}, map[string]any{"data": data})
		usage := map[string]any{"image_count": reserved["image_count"]}
		if tc.n == 128 {
			require.Equal(t, float64(128), measured["image_count"])
		} else {
			assert.Empty(t, measured)
		}
		maps.Copy(usage, measured)
		expr := `tier("image",u("image_count")*0.1)`
		result, err := billingexpr.ComputeTieredQuotaWithRequest(&billingexpr.BillingSnapshot{ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), ExprVersion: 1, QuotaPerUnit: 100, GroupRatio: 1, TaskUsageBilling: true}, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: usage})
		require.NoError(t, err)
		assert.Equal(t, tc.want*10, result.ActualQuotaAfterGroup)
	}
	imageCtx["requestBody"] = map[string]any{"prompt": "test", "n": 129}
	for _, hook := range []string{"extractUsage", "buildSubmitRequest"} {
		_, err := plugin.Engine.Call(t.Context(), hook, imageCtx)
		require.Error(t, err)
	}

	// 8. Missing output URL on terminal succeeded returns UNKNOWN (never IN_PROGRESS),
	// while a delivered URL stays SUCCESS even if a stale failure_reason/error.message is present,
	// and an empty URL carrying failure_reason returns FAILURE.
	missingVideoURL := callPluginMap(t, plugin, "parseTaskResult", queryCtx, map[string]any{
		"data": map[string]any{"id": "q360_vid_9", "status": "succeeded"},
	})
	assert.Equal(t, "UNKNOWN", missingVideoURL["status"])
	assert.Contains(t, missingVideoURL["reason"], "without output url")

	for _, tc := range []struct {
		name       string
		body       map[string]any
		wantStatus string
		wantURL    string
		wantReason string
	}{
		{
			name: "succeeded with url and failure_reason stays SUCCESS",
			body: map[string]any{
				"data": map[string]any{"id": "q360_vid_9", "status": "succeeded", "url": "https://cdn.360.cn/out.mp4", "failure_reason": "stale warning"},
			},
			wantStatus: "SUCCESS",
			wantURL:    "https://cdn.360.cn/out.mp4",
		},
		{
			name: "completed with url and error.message stays SUCCESS",
			body: map[string]any{
				"data":  map[string]any{"id": "q360_vid_9", "status": "completed", "video_url": "https://cdn.360.cn/out.mp4"},
				"error": map[string]any{"message": "non-fatal notice"},
			},
			wantStatus: "SUCCESS",
			wantURL:    "https://cdn.360.cn/out.mp4",
		},
		{
			name: "succeeded without url and with failure_reason fails",
			body: map[string]any{
				"data": map[string]any{"id": "q360_vid_9", "status": "succeeded", "failure_reason": "content blocked"},
			},
			wantStatus: "FAILURE",
			wantReason: "content blocked",
		},
		{
			name: "failed status with url still fails",
			body: map[string]any{
				"data": map[string]any{"id": "q360_vid_9", "status": "failed", "url": "https://cdn.360.cn/out.mp4", "failure_reason": "render aborted"},
			},
			wantStatus: "FAILURE",
			wantReason: "render aborted",
		},
		{
			name: "non-terminal status with failure_reason still fails",
			body: map[string]any{
				"data": map[string]any{"id": "q360_vid_9", "status": "processing", "failure_reason": "worker crashed"},
			},
			wantStatus: "FAILURE",
			wantReason: "worker crashed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := callPluginMap(t, plugin, "parseTaskResult", queryCtx, tc.body)
			assert.Equal(t, tc.wantStatus, res["status"])
			if tc.wantURL != "" {
				assert.Equal(t, tc.wantURL, res["url"])
			}
			if tc.wantReason != "" {
				assert.Equal(t, tc.wantReason, res["reason"])
			}
		})
	}

	// 9. buildVideoSubmitRequest hasMedia inspects rebuilt body.content for MiniMax-H3.
	h3RebuildDesc := callPluginMap(t, plugin, "buildSubmitRequest", map[string]any{
		"baseUrl": server.URL, "apiKey": "k360-test",
		"model": "MiniMax-H3", "upstreamModel": "minimax/MiniMax-H3",
		"requestBody": map[string]any{
			"content":          []any{map[string]any{"type": "text", "text": "dancer"}},
			"reference_images": []any{"https://cdn.example/ref.png"},
			"duration":         5,
			"resolution":       "768P",
		},
	})
	assert.Equal(t, "image_to_video", h3RebuildDesc["action"])

	// 10. Gemini aspect_ratio + resolution normalization and multipart empty n guard.
	gemCtx := map[string]any{
		"baseUrl": server.URL, "apiKey": "k360-test",
		"model": "gemini-3-pro-image-preview", "upstreamModel": "google/gemini-3-pro-image-preview",
		"requestBody": map[string]any{"prompt": "mountain", "aspect_ratio": "16:9", "resolution": "4K"},
	}
	gemDesc := callPluginMap(t, plugin, "buildSubmitRequest", gemCtx)
	assert.Equal(t, "1536x1024", gemDesc["body"].(map[string]any)["size"])
	gemUsage := callPluginMap(t, plugin, "extractUsage", gemCtx)
	assert.Equal(t, "4K", gemUsage["quality"])

	_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_image", "decodeRequest"}, map[string]any{
		"model": "gpt-image-2",
		"body": map[string]any{
			"kind":   "multipart",
			"fields": map[string][]string{"prompt": {"lamp"}, "n": {""}},
			"files":  []any{},
		},
	})
	require.NoError(t, err)

	// 11. Multipart /v1/videos parses boolean string flags cleanly instead of rejecting "true"/"false".
	mpVidVal, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
		"model": "wan3.0-video",
		"body": map[string]any{
			"kind":   "multipart",
			"fields": map[string][]string{"prompt": {"harbor"}, "duration": {"5"}, "resolution": {"720p"}, "generate_audio": {"false"}},
			"files":  []any{},
		},
	})
	require.NoError(t, err)
	mpVidBytes, err := common.Marshal(mpVidVal)
	require.NoError(t, err)
	var mpVidDecoded map[string]any
	require.NoError(t, common.Unmarshal(mpVidBytes, &mpVidDecoded))
	mpVidDesc := callPluginMap(t, plugin, "buildSubmitRequest", map[string]any{
		"baseUrl":       server.URL,
		"apiKey":        "k360-test",
		"model":         "wan3.0-video",
		"upstreamModel": "alibaba/wan3.0-video",
		"requestBody":   mpVidDecoded["requestBody"],
	})
	mpVidExtra := mpVidDesc["body"].(map[string]any)["extra_body"].(map[string]any)
	mpVidParams := mpVidExtra["parameters"].(map[string]any)
	assert.Equal(t, false, mpVidParams["audio"])

	// 12. [P0-3] Gemini image rejects conflicting top-level vs extra_body quality/size/resolution and takes highest tier conservatively.
	for _, badGemReq := range []map[string]any{
		{"prompt": "cat", "quality": "4K", "extra_body": map[string]any{"quality": "1K"}},
		{"prompt": "cat", "resolution": "4K", "extra_body": map[string]any{"size": "1K"}},
		{"prompt": "cat", "size": "4096x4096", "extra_body": map[string]any{"resolution": "2K"}},
		{"prompt": "cat", "extra_body": map[string]any{"size": "1K", "quality": "4K"}},
	} {
		_, err = plugin.Engine.Call(t.Context(), "extractUsage", map[string]any{
			"model": "gemini-3-pro-image-preview", "upstreamModel": "google/gemini-3-pro-image-preview",
			"requestBody": badGemReq,
		})
		require.Error(t, err, "conflicting Gemini tier must be rejected: %v", badGemReq)
	}
	for _, tc := range []struct {
		name string
		req  map[string]any
		want string
	}{
		{"size 1024x1024 + quality 4K bills 4K", map[string]any{"prompt": "cat", "size": "1024x1024", "quality": "4K"}, "4K"},
		{"size 4096x4096 + quality 1K bills 4K", map[string]any{"prompt": "cat", "size": "4096x4096", "quality": "1K"}, "4K"},
		{"extra_body 4K alone bills 4K", map[string]any{"prompt": "cat", "extra_body": map[string]any{"resolution": "4K"}}, "4K"},
	} {
		u := callPluginMap(t, plugin, "extractUsage", map[string]any{
			"model": "gemini-3-pro-image-preview", "upstreamModel": "google/gemini-3-pro-image-preview",
			"requestBody": tc.req,
		})
		assert.Equal(t, tc.want, u["quality"], tc.name)
	}

	// 13. [P1-18] Protected image-count extra_body fields are rejected with 400.
	for _, field := range []string{
		"n",
		"max_images",
		"sequential_image_generation",
		"sequential_image_generation_options",
		"layer_decomposition",
		"layer_decomposition_options",
	} {
		_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
			"baseUrl": server.URL, "apiKey": "k360-test",
			"model": "doubao-seedream-5.5", "upstreamModel": "bytedance/doubao-seedream-5.5",
			"requestBody": map[string]any{"prompt": "castle", "extra_body": map[string]any{field: 4}},
		})
		require.Error(t, err, "extra_body.%s must be rejected", field)
	}

	// 14. [P1-19] wan3.0-video: default 1080P reserve, MAX_VIDEO_SECONDS reserve with reference video,
	// input_video_duration + output_video_duration settlement, and early decodeRequest validation.
	wanDefaultUsage := callPluginMap(t, plugin, "extractUsage", map[string]any{
		"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
		"requestBody": map[string]any{"prompt": "harbor"},
	})
	assert.Equal(t, "1080P", wanDefaultUsage["resolution"])
	assert.Equal(t, float64(5), wanDefaultUsage["seconds"])

	wanRefVidUsage := callPluginMap(t, plugin, "extractUsage", map[string]any{
		"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
		"requestBody": map[string]any{"prompt": "edit", "duration": 5, "reference_videos": []any{"https://cdn.example/ref.mp4"}},
	})
	assert.Equal(t, float64(30), wanRefVidUsage["seconds"])
	wanOmitRefCtx := map[string]any{
		"baseUrl": "https://example.test", "model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
		"requestBody": map[string]any{"prompt": "edit", "reference_videos": []any{"https://cdn.example/ref.mp4"}},
	}
	assert.Equal(t, float64(30), callPluginMap(t, plugin, "extractUsage", wanOmitRefCtx)["seconds"])
	wanOmitRefBody := callPluginMap(t, plugin, "buildSubmitRequest", wanOmitRefCtx)["body"].(map[string]any)
	wanOmitRefParams := wanOmitRefBody["extra_body"].(map[string]any)["parameters"].(map[string]any)
	assert.Equal(t, float64(5), wanOmitRefBody["duration"])
	assert.Equal(t, float64(5), wanOmitRefParams["duration"])
	assert.Equal(t, "1080P", wanOmitRefParams["resolution"])

	wanSumSettled := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video"},
		map[string]any{},
		map[string]any{"data": map[string]any{"extra_data": map[string]any{"input_video_duration": 20, "output_video_duration": 15, "SR": 1080}}},
	)
	assert.Equal(t, float64(35), wanSumSettled["seconds"])
	assert.Equal(t, "1080P", wanSumSettled["resolution"])

	wanRefParsed := callPluginMap(t, plugin, "parseSubmitResponse", map[string]any{
		"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
		"requestBody": map[string]any{"prompt": "edit", "reference_videos": []any{"https://cdn.example/ref.mp4"}},
	}, map[string]any{"body": map[string]any{"data": map[string]any{"id": "wan_ref"}}})
	wanRefState, ok := wanRefParsed["state"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "video", wanRefState["media"])
	assert.Equal(t, true, wanRefState["hasReferenceVideo"])
	for _, tc := range []struct {
		name    string
		state   map[string]any
		body    map[string]any
		seconds float64
		keep    bool
	}{
		{"output duration settles", nil, map[string]any{"data": map[string]any{"duration": 6}}, 6, false},
		{"output_video_duration settles", nil, map[string]any{"data": map[string]any{"output_video_duration": 7}}, 7, false},
		{"blank input settles from output", nil, map[string]any{"data": map[string]any{"input_video_duration": "", "output_video_duration": 4}}, 4, false},
		{"duration_seconds settles", nil, map[string]any{"data": map[string]any{"duration_seconds": 9}}, 9, false},
		{"reference video keeps the reservation without input duration", wanRefState, map[string]any{"duration": 8, "resolution": "720P"}, 0, true},
	} {
		task := map[string]any{"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video"}
		if tc.state != nil {
			task["state"] = tc.state
		}
		settled := callPluginMap(t, plugin, "extractUsageOnComplete", task, map[string]any{}, tc.body)
		if tc.keep {
			assert.Empty(t, settled, tc.name)
			continue
		}
		assert.Equal(t, tc.seconds, settled["seconds"], tc.name)
	}

	_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
		"model": "wan3.0-video",
		"body":  map[string]any{"kind": "json", "value": map[string]any{"prompt": "bad", "duration": 5, "extra_body": map[string]any{"duration": 10}}},
	})
	require.Error(t, err, "conflicting duration must fail early in decodeRequest")
	_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
		"model": "wan3.0-video",
		"body":  map[string]any{"kind": "json", "value": map[string]any{"prompt": "bad", "resolution": "2K"}},
	})
	require.Error(t, err, "unsupported wan3 resolution must fail early in decodeRequest")

	// 15. [P0-2] Recursive extra_body smuggling rejection, case-variant canonicalization & duplicate key rejection,
	// and video extra.size/quality/seconds/duration_seconds validation.
	for _, smuggleReq := range []map[string]any{
		{"prompt": "cat", "extra_body": map[string]any{"generationConfig": map[string]any{"candidateCount": 4}}},
		{"prompt": "cat", "extra_body": map[string]any{"generation_config": map[string]any{"candidate_count": 4}}},
		{"prompt": "cat", "extra_body": map[string]any{"imageConfig": map[string]any{"imageSize": "4K"}}},
		{"prompt": "cat", "extra_body": map[string]any{"nested": map[string]any{"numberOfImages": 4}}},
		{"prompt": "cat", "extra_body": map[string]any{"nested": []any{map[string]any{"sample_count": 2}}}},
		{"prompt": "cat", "extra_body": map[string]any{"parameters": map[string]any{"maxImages": 4}}},
		{"prompt": "cat", "extra_body": map[string]any{"size": "1K", "Size": "4K"}},
		{"prompt": "cat", "extra_body": map[string]any{"quality": "1K", "Quality": "4K"}},
	} {
		_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
			"baseUrl": server.URL, "apiKey": "k360-test",
			"model": "gemini-3-pro-image-preview", "upstreamModel": "google/gemini-3-pro-image-preview",
			"requestBody": smuggleReq,
		})
		require.Error(t, err, "smuggled image extra_body must be rejected: %v", smuggleReq)
	}

	// Case-variant {"Size":"4K"} on Seedream canonicalizes to lowercase and bills 4K.
	seedreamCaseCtx := map[string]any{
		"baseUrl": server.URL, "apiKey": "k360-test",
		"model": "doubao-seedream-5.5", "upstreamModel": "bytedance/doubao-seedream-5.5",
		"requestBody": map[string]any{"prompt": "castle", "size": "1K", "extra_body": map[string]any{"Size": "4K"}},
	}
	seedreamCaseUsage := callPluginMap(t, plugin, "extractUsage", seedreamCaseCtx)
	assert.Equal(t, "4K", seedreamCaseUsage["quality"])
	seedreamCaseDesc := callPluginMap(t, plugin, "buildSubmitRequest", seedreamCaseCtx)
	seedreamCaseExtra := seedreamCaseDesc["body"].(map[string]any)["extra_body"].(map[string]any)
	assert.Equal(t, "4K", seedreamCaseExtra["size"])
	_, hasUpperSize := seedreamCaseExtra["Size"]
	assert.False(t, hasUpperSize)

	// Case-variant {"Quality":"4K"} on Gemini conflicts with top-level 1K and bills 4K when alone.
	_, err = plugin.Engine.Call(t.Context(), "extractUsage", map[string]any{
		"model": "gemini-3-pro-image-preview", "upstreamModel": "google/gemini-3-pro-image-preview",
		"requestBody": map[string]any{"prompt": "cat", "quality": "1K", "extra_body": map[string]any{"Quality": "4K"}},
	})
	require.Error(t, err)
	gemCaseUsage := callPluginMap(t, plugin, "extractUsage", map[string]any{
		"model": "gemini-3-pro-image-preview", "upstreamModel": "google/gemini-3-pro-image-preview",
		"requestBody": map[string]any{"prompt": "cat", "extra_body": map[string]any{"Quality": "4K"}},
	})
	assert.Equal(t, "4K", gemCaseUsage["quality"])

	// gpt-image-2 rejects conflicting extra_body.Size="4K" against quality="low" and strips Size from extra_body.
	_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
		"baseUrl": server.URL, "apiKey": "k360-test",
		"model": "gpt-image-2", "upstreamModel": "openai/gpt-image-2",
		"requestBody": map[string]any{"prompt": "lamp", "quality": "low", "extra_body": map[string]any{"Size": "4K"}},
	})
	require.Error(t, err)

	// Video case-variant & alias smuggling: extra.size/quality/seconds/duration_seconds and extraParams.seconds/duration_seconds.
	h3CaseUsage := callPluginMap(t, plugin, "extractUsage", map[string]any{
		"model": "MiniMax-H3", "upstreamModel": "minimax/MiniMax-H3",
		"requestBody": map[string]any{"prompt": "dancer", "extra_body": map[string]any{"Resolution": "2K", "Duration": 15}},
	})
	assert.Equal(t, "2K", h3CaseUsage["resolution"])
	assert.Equal(t, float64(15), h3CaseUsage["seconds"])

	for _, badWanExtra := range []map[string]any{
		{"Resolution": "2K", "Duration": 15},
		{"size": "2K"},
		{"quality": "2K"},
		{"seconds": 45},
		{"duration_seconds": 45},
		{"parameters": map[string]any{"seconds": 45}},
		{"parameters": map[string]any{"duration_seconds": 45}},
		{"duration": 5, "Duration": 15},
	} {
		_, err = plugin.Engine.Call(t.Context(), "extractUsage", map[string]any{
			"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
			"requestBody": map[string]any{"prompt": "harbor", "extra_body": badWanExtra},
		})
		require.Error(t, err, "invalid wan3 extra_body must be rejected: %v", badWanExtra)
	}

	wanExtraSecCtx := map[string]any{
		"baseUrl": server.URL, "apiKey": "k360-test",
		"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
		"requestBody": map[string]any{"prompt": "harbor", "extra_body": map[string]any{"size": "720P", "seconds": 12}},
	}
	wanExtraSecUsage := callPluginMap(t, plugin, "extractUsage", wanExtraSecCtx)
	assert.Equal(t, "720P", wanExtraSecUsage["resolution"])
	assert.Equal(t, float64(12), wanExtraSecUsage["seconds"])
	wanExtraSecDesc := callPluginMap(t, plugin, "buildSubmitRequest", wanExtraSecCtx)
	wanExtraSecParams := wanExtraSecDesc["body"].(map[string]any)["extra_body"].(map[string]any)["parameters"].(map[string]any)
	assert.Equal(t, "720P", wanExtraSecParams["resolution"])
	assert.Equal(t, float64(12), wanExtraSecParams["duration"])
	_, hasLeakySize := wanExtraSecParams["size"]
	assert.False(t, hasLeakySize)
	_, hasLeakySeconds := wanExtraSecParams["seconds"]
	assert.False(t, hasLeakySeconds)

	// 16. [P0-3] wan3.0-video 30s reference-video reserve cannot be bypassed via empty/image-only input.media.
	for _, bypassRefReq := range []map[string]any{
		{"prompt": "edit", "duration": 5, "input": map[string]any{"media": []any{}}, "video_url": "https://cdn.example/ref.mp4"},
		{
			"duration": 5,
			"content": []any{
				map[string]any{"type": "text", "text": "edit"},
				map[string]any{"type": "video_url", "video_url": map[string]any{"url": "https://cdn.example/ref.mp4"}},
			},
			"extra_body": map[string]any{"input": map[string]any{"media": []any{}}},
		},
		{
			"prompt":    "edit",
			"duration":  5,
			"input":     map[string]any{"media": []any{map[string]any{"type": "first_frame", "url": "https://cdn.example/f.png"}}},
			"video_url": "https://cdn.example/ref.mp4",
		},
	} {
		bypassRefUsage := callPluginMap(t, plugin, "extractUsage", map[string]any{
			"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
			"requestBody": bypassRefReq,
		})
		assert.Equal(t, float64(30), bypassRefUsage["seconds"], "reference video must always reserve 30s: %v", bypassRefReq)
	}

	// 17. [P2-27] wan3.0-video parity: WxH size, duration:-1 reserves 30s, and input.prompt-only payloads.
	for _, tc := range []struct{ size, wantRes, wantRatio string }{
		{"1280x720", "720P", "16:9"},
		{"720x1280", "720P", "9:16"},
		{"1920x1080", "1080P", "16:9"},
		{"1080x1920", "1080P", "9:16"},
	} {
		wxhCtx := map[string]any{
			"baseUrl": server.URL, "apiKey": "k360-test",
			"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
			"requestBody": map[string]any{"prompt": "harbor", "size": tc.size},
		}
		wxhUsage := callPluginMap(t, plugin, "extractUsage", wxhCtx)
		assert.Equal(t, tc.wantRes, wxhUsage["resolution"], tc.size)
		wxhDesc := callPluginMap(t, plugin, "buildSubmitRequest", wxhCtx)
		wxhParams := wxhDesc["body"].(map[string]any)["extra_body"].(map[string]any)["parameters"].(map[string]any)
		assert.Equal(t, tc.wantRes, wxhParams["resolution"], tc.size)
		assert.Equal(t, tc.wantRatio, wxhParams["ratio"], tc.size)
	}

	wanAutoDurCtx := map[string]any{
		"baseUrl": server.URL, "apiKey": "k360-test",
		"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
		"requestBody": map[string]any{"prompt": "harbor", "duration": -1, "resolution": "720P"},
	}
	wanAutoUsage := callPluginMap(t, plugin, "extractUsage", wanAutoDurCtx)
	assert.Equal(t, float64(30), wanAutoUsage["seconds"])
	wanAutoDesc := callPluginMap(t, plugin, "buildSubmitRequest", wanAutoDurCtx)
	assert.Equal(t, float64(-1), wanAutoDesc["body"].(map[string]any)["duration"])
	assert.Equal(t, float64(-1), wanAutoDesc["body"].(map[string]any)["extra_body"].(map[string]any)["parameters"].(map[string]any)["duration"])

	_, err = plugin.Engine.Call(t.Context(), "extractUsage", map[string]any{
		"model": "MiniMax-H3", "upstreamModel": "minimax/MiniMax-H3",
		"requestBody": map[string]any{"prompt": "dancer", "duration": -1},
	})
	require.Error(t, err, "MiniMax-H3 must reject duration:-1")

	wanInputPromptVal, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
		"model": "wan3.0-video",
		"body":  map[string]any{"kind": "json", "value": map[string]any{"input": map[string]any{"prompt": "input-only dragon"}}},
	})
	require.NoError(t, err)
	wanInputPromptBytes, err := common.Marshal(wanInputPromptVal)
	require.NoError(t, err)
	var wanInputPromptDecoded map[string]any
	require.NoError(t, common.Unmarshal(wanInputPromptBytes, &wanInputPromptDecoded))
	wanInputPromptDesc := callPluginMap(t, plugin, "buildSubmitRequest", map[string]any{
		"baseUrl": server.URL, "apiKey": "k360-test",
		"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
		"requestBody": wanInputPromptDecoded["requestBody"],
	})
	assert.Equal(t, "input-only dragon", wanInputPromptDesc["body"].(map[string]any)["extra_body"].(map[string]any)["input"].(map[string]any)["prompt"])

	// 18. [P1-9] Real moejs@v0.1.0 prototype-pollution guard: "__proto__", "__PROTO__", "_proto_",
	// "constructor", and "prototype" never mutate [[Prototype]] or leak into outbound extra_body,
	// while legitimate keys like "protocol" and "prototype_id" are preserved.
	protoSubmitDesc := callPluginMap(t, plugin, "buildSubmitRequest", map[string]any{
		"baseUrl": server.URL, "apiKey": "k360-test",
		"model": "doubao-seedream-5.5", "upstreamModel": "bytedance/doubao-seedream-5.5",
		"requestBody": map[string]any{
			"prompt":    "fortress",
			"__proto__": map[string]any{"polluted": "top"},
			"extra_body": map[string]any{
				"__proto__":    map[string]any{"polluted": "lower"},
				"__PROTO__":    map[string]any{"polluted": "upper"},
				"_proto_":      map[string]any{"polluted": "wrapped"},
				"constructor":  map[string]any{"prototype": map[string]any{"polluted": "ctor"}},
				"prototype":    map[string]any{"polluted": "proto"},
				"protocol":     "v2",
				"prototype_id": "pid_123",
			},
		},
	})
	protoExtra := protoSubmitDesc["body"].(map[string]any)["extra_body"].(map[string]any)
	assert.Equal(t, "v2", protoExtra["protocol"])
	assert.Equal(t, "pid_123", protoExtra["prototype_id"])
	for _, blockedKey := range []string{"__proto__", "__PROTO__", "_proto_", "constructor", "prototype", "polluted"} {
		_, leaked := protoExtra[blockedKey]
		assert.False(t, leaked, "blocked proto key %q must not leak into extra_body", blockedKey)
	}
	cleanFollowupDesc := callPluginMap(t, plugin, "buildSubmitRequest", map[string]any{
		"baseUrl": server.URL, "apiKey": "k360-test",
		"model": "gpt-image-2", "upstreamModel": "openai/gpt-image-2",
		"requestBody": map[string]any{"prompt": "clean check"},
	})
	_, hasPollutedOnClean := cleanFollowupDesc["body"].(map[string]any)["polluted"]
	assert.False(t, hasPollutedOnClean, "Object.prototype in pooled moejs runtime must remain unpolluted")

	// 19. [P1-10] Reference-video 30s reservation & forbidden-scheme rejection across req.input, extra_body, and extra_body.input.
	for _, tc := range []struct {
		name string
		req  map[string]any
	}{
		{"input.video_url", map[string]any{"prompt": "edit", "duration": 5, "input": map[string]any{"video_url": "https://cdn.example/ref.mp4"}}},
		{"input.reference_videos", map[string]any{"prompt": "edit", "duration": 5, "input": map[string]any{"reference_videos": []any{"https://cdn.example/ref.mp4"}}}},
		{"input.content video_url", map[string]any{"prompt": "edit", "duration": 5, "input": map[string]any{"content": []any{map[string]any{"type": "video_url", "video_url": map[string]any{"url": "https://cdn.example/ref.mp4"}}}}}},
		{"extra_body.video_url", map[string]any{"prompt": "edit", "duration": 5, "extra_body": map[string]any{"video_url": "https://cdn.example/ref.mp4"}}},
		{"extra_body.Video_Url", map[string]any{"prompt": "edit", "duration": 5, "extra_body": map[string]any{"Video_Url": "https://cdn.example/ref.mp4"}}},
		{"extra_body.refVideos", map[string]any{"prompt": "edit", "duration": 5, "extra_body": map[string]any{"refVideos": []any{"https://cdn.example/ref.mp4"}}}},
		{"extra_body.content video_url", map[string]any{"prompt": "edit", "duration": 5, "extra_body": map[string]any{"content": []any{map[string]any{"type": "video_url", "url": "https://cdn.example/ref.mp4"}}}}},
		{"extra_body.input.video_url", map[string]any{"prompt": "edit", "duration": 5, "extra_body": map[string]any{"input": map[string]any{"video_url": "https://cdn.example/ref.mp4"}}}},
		{"extra_body.input.input_video", map[string]any{"prompt": "edit", "duration": 5, "extra_body": map[string]any{"input": map[string]any{"input_video": "https://cdn.example/ref.mp4"}}}},
		{"extra_body.input.ref_videos", map[string]any{"prompt": "edit", "duration": 5, "extra_body": map[string]any{"input": map[string]any{"ref_videos": []any{"https://cdn.example/ref.mp4"}}}}},
		{"extra_body.input.media video_url", map[string]any{"prompt": "edit", "duration": 5, "extra_body": map[string]any{"input": map[string]any{"media": []any{map[string]any{"type": "reference_video", "video_url": "https://cdn.example/ref.mp4"}}}}}},
	} {
		refU := callPluginMap(t, plugin, "extractUsage", map[string]any{
			"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
			"requestBody": tc.req,
		})
		assert.Equal(t, float64(30), refU["seconds"], "reference video via %s must reserve 30s", tc.name)
	}

	for _, badSchemeReq := range []map[string]any{
		{"prompt": "bad", "video_url": "file:///etc/passwd"},
		{"prompt": "bad", "input": map[string]any{"video_url": "file:///etc/passwd"}},
		{"prompt": "bad", "input": map[string]any{"media": []any{map[string]any{"type": "reference_video", "video_url": "asset://secret"}}}},
		{"prompt": "bad", "extra_body": map[string]any{"video_url": "asset://secret"}},
		{"prompt": "bad", "extra_body": map[string]any{"Video_Url": "file:///etc/passwd"}},
		{"prompt": "bad", "extra_body": map[string]any{"input": map[string]any{"video_url": "file:///etc/passwd"}}},
		{"prompt": "bad", "extra_body": map[string]any{"content": []any{map[string]any{"type": "video_url", "video_url": map[string]any{"url": "javascript:alert(1)"}}}}},
	} {
		_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "wan3.0-video",
			"body":  map[string]any{"kind": "json", "value": badSchemeReq},
		})
		require.Error(t, err, "decodeRequest must reject forbidden media scheme: %v", badSchemeReq)

		_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
			"baseUrl": server.URL, "apiKey": "k360-test",
			"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
			"requestBody": badSchemeReq,
		})
		require.Error(t, err, "buildSubmitRequest must reject forbidden media scheme: %v", badSchemeReq)
	}
	// Prompt text mentioning file:// must not trigger false positive media scheme rejection.
	promptWithScheme := callPluginMap(t, plugin, "extractUsage", map[string]any{
		"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video",
		"requestBody": map[string]any{"prompt": "terminal screen displaying file:///tmp/demo.txt", "duration": 5},
	})
	assert.Equal(t, float64(5), promptWithScheme["seconds"])

	// 20. [P2-15] gpt-image-2 allows quality:"high" + extra_body:{size:"1024x1024"} without false conflict,
	// and wan3 extractUsageOnComplete falls through explicit JSON null to data.*/usage.* fields.
	gptHighWithPxSizeCtx := map[string]any{
		"baseUrl": server.URL, "apiKey": "k360-test",
		"model": "gpt-image-2", "upstreamModel": "openai/gpt-image-2",
		"requestBody": map[string]any{"prompt": "lamp", "quality": "high", "extra_body": map[string]any{"size": "1024x1024"}},
	}
	gptHighDesc := callPluginMap(t, plugin, "buildSubmitRequest", gptHighWithPxSizeCtx)
	assert.Equal(t, "high", gptHighDesc["body"].(map[string]any)["quality"])
	assert.Equal(t, "1024x1024", gptHighDesc["body"].(map[string]any)["size"])
	gptHighUsage := callPluginMap(t, plugin, "extractUsage", gptHighWithPxSizeCtx)
	assert.Equal(t, "2K", gptHighUsage["quality"])

	wanNullFallbackSettled := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "wan3.0-video", "upstreamModel": "alibaba/wan3.0-video"},
		map[string]any{},
		map[string]any{
			"data": map[string]any{
				"extra_data":           map[string]any{"input_video_duration": nil, "output_video_duration": nil, "SR": nil},
				"input_video_duration": 12,
				"duration":             8,
			},
			"usage": map[string]any{"SR": 720},
		},
	)
	assert.Equal(t, float64(20), wanNullFallbackSettled["seconds"])
	assert.Equal(t, "720P", wanNullFallbackSettled["resolution"])
}

func TestH100ClusterPluginRelayChainsAndTasks(t *testing.T) {
	plugin, found := jsplugin.DefaultRegistry.Generation().Get("h100-cluster")
	require.True(t, found)

	pngBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
	mp3Bytes := []byte("ID3\x03\x00\x00\x00\x00\x00\x00audio")
	var imgPolls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "h100-secret", r.Header.Get("X-Api-Key"))
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/jobs/json":
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			var reqBody map[string]any
			require.NoError(t, common.Unmarshal(raw, &reqBody))
			w.Header().Set("Content-Type", "application/json")
			svc, _ := reqBody["service"].(string)
			_, _ = w.Write([]byte(`{"job_id":"job_` + svc + `_1","service":"` + svc + `","status":"queued"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/jobs/job_h3image_1":
			w.Header().Set("Content-Type", "application/json")
			if imgPolls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"job_id":"job_h3image_1","status":"processing"}`))
			} else {
				_, _ = w.Write([]byte(`{"job_id":"job_h3image_1","status":"completed"}`))
			}
		case r.Method == http.MethodGet && r.URL.Path == "/v1/jobs/job_ltx_5/result":
			_, _ = w.Write([]byte("video-bytes"))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/jobs/job_h3image_1/result":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/jobs/job_voxcpm_1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"job_id":"job_voxcpm_1","status":"completed"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/jobs/job_voxcpm_1/result":
			assert.Equal(t, "mp3", r.URL.Query().Get("format"))
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write(mp3Bytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	runRelayChain := func(path, model string, payload []byte) ([]time.Duration, jsplugin.ConvertedResponse) {
		hookCtx := jsplugin.HookContext{BaseURL: server.URL, Path: path}
		firstReq, err := plugin.CallConvertRequest(t.Context(), hookCtx, jsplugin.ConvertInput{
			Path:  path,
			Model: model,
			Body:  payload,
		})
		require.NoError(t, err)
		require.Equal(t, "/v1/jobs/json", firstReq.Path)

		var delays []time.Duration
		currentReq := firstReq
		state := firstReq.State
		for range 8 {
			method := currentReq.Method
			if method == "" {
				method = http.MethodPost
			}
			var reader io.Reader
			if len(currentReq.Body) > 0 {
				reader = bytes.NewReader(currentReq.Body)
			}
			httpReq, reqErr := http.NewRequestWithContext(t.Context(), method, server.URL+currentReq.Path, reader)
			require.NoError(t, reqErr)
			httpReq.Header.Set("X-Api-Key", "h100-secret")
			if len(currentReq.Body) > 0 {
				httpReq.Header.Set("Content-Type", "application/json")
			}
			resp, doErr := server.Client().Do(httpReq)
			require.NoError(t, doErr)
			rawBody, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.NoError(t, readErr)

			headers := map[string]string{"Content-Type": resp.Header.Get("Content-Type")}
			converted, upErr, callErr := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{
				BaseURL: server.URL,
				Path:    path,
				State:   state,
			}, resp.StatusCode, headers, rawBody)
			require.NoError(t, callErr)
			require.Nil(t, upErr)
			if converted.Next == nil {
				return delays, converted
			}
			if converted.Next.Delay > 0 {
				delays = append(delays, converted.Next.Delay)
			}
			currentReq = *converted.Next
			state = converted.State
		}
		t.Fatalf("relay chain for %s did not terminate", model)
		return nil, jsplugin.ConvertedResponse{}
	}

	// 1. Image relay multi-step chain: exponential backoff + binary bodyBase64 -> OpenAI b64_json.
	imgDelays, imgFinal := runRelayChain("/v1/images/generations", "minimax-h3-image", []byte(`{"prompt":"tokyo rain","size":"16:9","quality":"auto","num_inference_steps":6}`))
	assert.Equal(t, []time.Duration{1 * time.Second, 2 * time.Second}, imgDelays)
	var imgOut struct {
		Created int64 `json:"created"`
		Data    []struct {
			B64JSON string `json:"b64_json"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(imgFinal.Body, &imgOut))
	require.Len(t, imgOut.Data, 1)
	decodedPNG, err := base64.StdEncoding.DecodeString(imgOut.Data[0].B64JSON)
	require.NoError(t, err)
	assert.Equal(t, pngBytes, decodedPNG)

	// 2. TTS relay multi-step chain: voxcpm2 -> binary audio response.
	ttsDelays, ttsFinal := runRelayChain("/v1/audio/speech", "voxcpm2", []byte(`{"input":"hello","response_format":"mp3","instructions":"calm"}`))
	assert.Equal(t, []time.Duration{1 * time.Second}, ttsDelays)
	assert.Equal(t, "audio/mpeg", ttsFinal.ContentType)
	assert.Equal(t, mp3Bytes, ttsFinal.Body)

	// 3. Multipart /v1/images/edits for flux3 converts to multipart /v1/jobs.
	editReq, err := plugin.CallConvertRequest(t.Context(), jsplugin.HookContext{BaseURL: server.URL, Path: "/v1/images/edits"}, jsplugin.ConvertInput{
		Path:  "/v1/images/edits",
		Model: "flux3",
		Form: &jsplugin.RequestForm{
			Fields: map[string][]string{"prompt": {"snowy rooftops"}},
			Files:  []jsplugin.RequestFile{{Field: "image", Filename: "src.png", ContentType: "image/png", Size: 256}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "/v1/jobs", editReq.Path)
	require.NotNil(t, editReq.Form)
	assert.Equal(t, []string{"flux3"}, editReq.Form.Fields["service"])
	require.Len(t, editReq.Form.Files, 1)
	assert.Equal(t, "input_image", editReq.Form.Files[0].Field)
	assert.Equal(t, "image", editReq.Form.Files[0].From)

	// 4. Task part: native /v1/extract/html, video content proxy with X-Api-Key, SSRF guard on user media URL.
	extractDecodedVal, err := plugin.Engine.CallPath(t.Context(), "native", []string{"createExtract"}, map[string]any{
		"body": map[string]any{"kind": "json", "value": map[string]any{"html": "<article>Hi</article>", "output_format": "md"}},
	})
	require.NoError(t, err)
	extBytes, err := common.Marshal(extractDecodedVal)
	require.NoError(t, err)
	var extDecoded map[string]any
	require.NoError(t, common.Unmarshal(extBytes, &extDecoded))
	assert.Equal(t, "mineru-html", extDecoded["model"])

	contentReq := callPluginMap(t, plugin, "buildContentRequest", map[string]any{
		"baseUrl":        server.URL,
		"apiKey":         "h100-secret",
		"upstreamTaskId": "job_ltx_5",
		"artifactKey":    "video",
		"clientRequest":  map[string]any{"method": "GET"},
	})
	assert.Equal(t, server.URL+"/v1/jobs/job_ltx_5/result", contentReq["url"])
	contentHeaders, _ := contentReq["headers"].(map[string]any)
	assert.Equal(t, "h100-secret", contentHeaders["X-Api-Key"])
	completed := callPluginMap(t, plugin, "parseTaskResult", map[string]any{}, map[string]any{"status": "completed"})
	require.Equal(t, "SUCCESS", completed["status"])
	assert.NotContains(t, completed, "url")
	for action, want := range map[string]string{"extract": "result", "video": "video"} {
		artifacts, err := plugin.Engine.Call(t.Context(), "listArtifacts", map[string]any{"status": completed["status"], "action": action})
		require.NoError(t, err)
		raw, err := common.Marshal(artifacts)
		require.NoError(t, err)
		var listed []struct{ Key string }
		require.NoError(t, common.Unmarshal(raw, &listed))
		require.Len(t, listed, 1)
		assert.Equal(t, want, listed[0].Key)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, contentReq["url"].(string), nil)
	require.NoError(t, err)
	request.Header.Set("X-Api-Key", contentHeaders["X-Api-Key"].(string))
	download, err := server.Client().Do(request)
	require.NoError(t, err)
	defer download.Body.Close()
	video, err := io.ReadAll(download.Body)
	require.NoError(t, err)
	assert.Equal(t, "video-bytes", string(video))

	// 4b. [P1-17] SSRF guard rejects backslashes, control chars, shorthand numeric/octal/hex hosts, and non-public/invalid IPv6 literals.
	for _, ssrfURL := range []string{
		"http://127.0.0.1/private.png",
		"http://127.1/private.png",
		"http://10.1/private.png",
		"http://169.254.43518/meta-data",
		"http://2130706433/private.png",
		"http://0177.0.0.1/private.png",
		"http://0x7f.0.0.1/private.png",
		`http://cdn.example.com\@127.0.0.1/private.png`,
		"http://cdn.example.com/\x00bad.png",
		"http://cdn.example.com/\x1fbad.png",
		"http://cdn.example.com/\x7fbad.png",
		"http://cdn.example.com/\nbad.png",
		"http://[::1]/private.png",
		"http://[::]/private.png",
		"http://[::127.0.0.1]/private.png",
		"http://[0:0:0:0:0:ffff:7f00:0001]/private.png",
		"http://[64:ff9b::127.0.0.1]/private.png",
		"http://[fe80::1]/private.png",
		"http://[fd12:3456::1]/private.png",
		"http://[ff02::1]/private.png",
		"http://[::1]junk/private.png",
		"http://127\u30020\u30020\u30021/private.png",
		"http://127\uff0e0\uff0e0\uff0e1/private.png",
		"http://127\uff610\uff610\uff611/private.png",
		"http://127\u30020.0.1/private.png",
		"http://localhost\u3002localdomain/private.png",
	} {
		_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
			"baseUrl":     server.URL,
			"apiKey":      "h100-secret",
			"model":       "ltx-2.3",
			"requestBody": map[string]any{"prompt": "test", "image_url": ssrfURL},
		})
		require.Error(t, err, "SSRF URL must be rejected: %q", ssrfURL)
	}
	// Public IPv6 literal, ASCII domain, and punycode IDN remain allowed.
	for _, safeURL := range []string{
		"https://cdn.example.com/ok.png",
		"https://cdn.example.com/图像.png",
		"https://xn--nxasmq6b.com/ok.png",
		"http://[2606:4700:4700::1111]/ok.png",
	} {
		safeDesc := callPluginMap(t, plugin, "buildSubmitRequest", map[string]any{
			"baseUrl":     server.URL,
			"apiKey":      "h100-secret",
			"model":       "ltx-2.3",
			"requestBody": map[string]any{"prompt": "test", "image_url": safeURL},
		})
		assert.Equal(t, safeURL, safeDesc["body"].(map[string]any)["params"].(map[string]any)["image_url"])
	}

	// 5. minimax-h3-image rejects n !== 1 and convertResponse rejects ZIP payloads with 502.
	for _, badN := range []string{`{"prompt":"cat","n":2}`, `{"prompt":"cat","n":0}`} {
		_, err = plugin.CallConvertRequest(t.Context(), jsplugin.HookContext{BaseURL: server.URL, Path: "/v1/images/generations"}, jsplugin.ConvertInput{
			Path: "/v1/images/generations", Model: "minimax-h3-image", Body: []byte(badN),
		})
		require.Error(t, err, badN)
	}
	zipState := []byte(`{"kind":"image","service":"h3image","step":"result","jobId":"job_zip"}`)
	zipBytes := []byte{'P', 'K', 0x03, 0x04, 0x14, 0x00, 0x00, 0x00}
	for _, tc := range []struct {
		name string
		ct   string
		body []byte
	}{
		{"zip content-type", "application/zip", []byte("not-png")},
		{"zip magic bytes", "application/octet-stream", zipBytes},
	} {
		_, upErr, callErr := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{BaseURL: server.URL, Path: "/v1/images/generations", State: zipState}, http.StatusOK, map[string]string{"Content-Type": tc.ct}, tc.body)
		require.NoError(t, callErr, tc.name)
		require.NotNil(t, upErr, tc.name)
		assert.Equal(t, http.StatusBadGateway, upErr.Status, tc.name)
	}

	// 6. mineru-html createExtract rejects multipart file upload without JSON html text.
	_, err = plugin.Engine.CallPath(t.Context(), "native", []string{"createExtract"}, map[string]any{
		"body": map[string]any{
			"kind":   "multipart",
			"fields": map[string][]string{},
			"files":  []any{map[string]any{"field": "file", "ref": "request_file:file", "filename": "page.html"}},
		},
	})
	require.Error(t, err)

	// 7. [P0-2] Video billing safety: ltx-2.3 enforces integer >= 1s; flashvsr/latentsync ignore client duration
	// and always reserve MAX_VIDEO_SECONDS (30s); extractUsageOnComplete settles derived duration up to 3600s.
	ltxUsage := callPluginMap(t, plugin, "extractUsage", map[string]any{
		"model": "ltx-2.3", "upstreamModel": "ltx-2.3",
		"requestBody": map[string]any{"prompt": "city timelapse", "num_frames": 720, "frame_rate": 24},
	})
	assert.Equal(t, float64(30), ltxUsage["seconds"])

	for _, badDur := range []any{-5, 0, 0.0001, 0.5, 1.5, 31, "abc"} {
		_, err = plugin.Engine.Call(t.Context(), "extractUsage", map[string]any{
			"model": "ltx-2.3", "upstreamModel": "ltx-2.3",
			"requestBody": map[string]any{"prompt": "city", "duration": badDur},
		})
		require.Error(t, err, "ltx-2.3 duration=%v must be rejected", badDur)
	}
	ltxValidDur := callPluginMap(t, plugin, "extractUsage", map[string]any{
		"model": "ltx-2.3", "upstreamModel": "ltx-2.3",
		"requestBody": map[string]any{"prompt": "city", "duration": "5"},
	})
	assert.Equal(t, float64(5), ltxValidDur["seconds"])

	for _, vidModel := range []string{"flashvsr", "latentsync-1.6"} {
		for _, clientDur := range []any{nil, 0.0001, 1, 5, 45} {
			reqBody := map[string]any{}
			if clientDur != nil {
				reqBody["duration"] = clientDur
			}
			res := callPluginMap(t, plugin, "extractUsage", map[string]any{
				"model": vidModel, "upstreamModel": vidModel,
				"requestBody": reqBody,
			})
			assert.Equal(t, float64(30), res["seconds"], "%s must ignore client duration=%v and reserve 30s", vidModel, clientDur)
		}
	}

	longSettled := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "flashvsr", "upstreamModel": "flashvsr"},
		map[string]any{},
		map[string]any{"service": "flashvsr", "plan": map[string]any{"input_frames": 2880, "fps": 24}},
	)
	assert.Equal(t, float64(120), longSettled["seconds"], "derived duration > 30s must settle instead of falling back to reservation")

	clampedSettled := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "flashvsr", "upstreamModel": "flashvsr"},
		map[string]any{},
		map[string]any{"service": "flashvsr", "plan": map[string]any{"input_frames": 100000, "fps": 24}},
	)
	assert.Equal(t, float64(3600), clampedSettled["seconds"], "derived duration > 3600s must clamp to host ceiling 3600s")

	// [P2-24] ltx-2.3 defaults fps=24 when num_frames is present without frame_rate/plan and takes max(derived, paramDuration).
	ltxNoFpsSettled := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "ltx-2.3", "upstreamModel": "ltx-2.3"},
		map[string]any{},
		map[string]any{"service": "ltx", "params": map[string]any{"duration": 1, "num_frames": 720}},
	)
	assert.Equal(t, float64(30), ltxNoFpsSettled["seconds"])

	ltxMaxDurSettled := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "ltx-2.3", "upstreamModel": "ltx-2.3"},
		map[string]any{},
		map[string]any{"service": "ltx", "params": map[string]any{"duration": 10, "num_frames": 120, "frame_rate": 24}},
	)
	assert.Equal(t, float64(10), ltxMaxDurSettled["seconds"])

	ltxBoolDurSettled := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "ltx-2.3", "upstreamModel": "ltx-2.3"},
		map[string]any{},
		map[string]any{"service": "ltx", "params": map[string]any{"duration": true}},
	)
	assert.Empty(t, ltxBoolDurSettled)

	extractDoneUsage := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "custom-alias", "upstreamModel": "mineru-html"},
		map[string]any{},
		map[string]any{"status": "completed"},
	)
	assert.Equal(t, float64(1), extractDoneUsage["count"])

	// 8. Multipart /v1/images/edits parses numeric/boolean fields cleanly, omits seed:-1, rejects seed<-1 & steps outside 4..12.
	h3EditReq, err := plugin.CallConvertRequest(t.Context(), jsplugin.HookContext{BaseURL: server.URL, Path: "/v1/images/edits"}, jsplugin.ConvertInput{
		Path:  "/v1/images/edits",
		Model: "minimax-h3-image",
		Form: &jsplugin.RequestForm{
			Fields: map[string][]string{
				"prompt":              {"portrait"},
				"width":               {"1024"},
				"height":              {"1024"},
				"guidance_scale":      {"3.5"},
				"seed":                {"-1"},
				"num_inference_steps": {"8"},
				"enhance_prompt":      {"false"},
				"output_quality":      {""},
			},
			Files: []jsplugin.RequestFile{{Field: "image", Filename: "src.png", ContentType: "image/png", Size: 128}},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, h3EditReq.Form)
	var h3EditParams map[string]any
	require.NoError(t, common.Unmarshal([]byte(h3EditReq.Form.Fields["params"][0]), &h3EditParams))
	assert.Equal(t, float64(1024), h3EditParams["width"])
	assert.Equal(t, 3.5, h3EditParams["guidance_scale"])
	assert.Equal(t, float64(8), h3EditParams["num_inference_steps"])
	assert.Equal(t, false, h3EditParams["enhance_prompt"])
	_, hasOmittedSeed := h3EditParams["seed"]
	assert.False(t, hasOmittedSeed, "seed: -1 must be omitted")
	_, hasEmptyOutQ := h3EditParams["output_quality"]
	assert.False(t, hasEmptyOutQ, "empty string must not convert to 0")

	for _, badFields := range []map[string][]string{
		{"prompt": {"p"}, "seed": {"-2"}},
		{"prompt": {"p"}, "seed": {"abc"}},
		{"prompt": {"p"}, "num_inference_steps": {"3"}},
		{"prompt": {"p"}, "num_inference_steps": {"13"}},
	} {
		_, err = plugin.CallConvertRequest(t.Context(), jsplugin.HookContext{BaseURL: server.URL, Path: "/v1/images/edits"}, jsplugin.ConvertInput{
			Path:  "/v1/images/edits",
			Model: "minimax-h3-image",
			Form: &jsplugin.RequestForm{
				Fields: badFields,
				Files:  []jsplugin.RequestFile{{Field: "image", Filename: "src.png", ContentType: "image/png", Size: 128}},
			},
		})
		require.Error(t, err, badFields)
	}

	// 9. [P2-15] h100-cluster: explicit JSON null in duration falls through to duration_seconds/seconds,
	// and params.duration > 3600 clamps to 3600 instead of dropping to 0.
	ltxNullToDurSec := callPluginMap(t, plugin, "extractUsage", map[string]any{
		"model": "ltx-2.3", "upstreamModel": "ltx-2.3",
		"requestBody": map[string]any{"prompt": "city", "duration": nil, "duration_seconds": 12},
	})
	assert.Equal(t, float64(12), ltxNullToDurSec["seconds"])

	ltxNullToSecDesc := callPluginMap(t, plugin, "buildSubmitRequest", map[string]any{
		"baseUrl": server.URL, "apiKey": "h100-secret",
		"model": "ltx-2.3", "upstreamModel": "ltx-2.3",
		"requestBody": map[string]any{"prompt": "city", "duration": nil, "duration_seconds": nil, "seconds": 9},
	})
	assert.Equal(t, float64(9), ltxNullToSecDesc["body"].(map[string]any)["params"].(map[string]any)["duration"])

	oversizedParamDurSettled := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "ltx-2.3", "upstreamModel": "ltx-2.3"},
		map[string]any{},
		map[string]any{"service": "ltx", "params": map[string]any{"duration": 5000}},
	)
	assert.Equal(t, float64(3600), oversizedParamDurSettled["seconds"], "params.duration > 3600 must clamp to 3600 instead of dropping to 0")
}

func TestDashScopeExtraPluginTTSASRAndTripo3D(t *testing.T) {
	plugin, found := jsplugin.DefaultRegistry.Generation().Get("dashscope-extra")
	require.True(t, found)

	audioBytes := []byte("ID3\x03\x00dashscope-audio")
	const allowedOSSAudioURL = "https://dashscope-result-bj.oss-cn-beijing.aliyuncs.com/audio.mp3?Signature=abc"

	var dsSawAuth string
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dsSawAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/services/aigc/multimodal-generation/generation":
			_, _ = w.Write([]byte(`{"output":{"audio":{"url":"` + allowedOSSAudioURL + `"}}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/services/aigc/video-generation/3d-generation":
			assert.Equal(t, "enable", r.Header.Get("X-DashScope-Async"))
			_, _ = w.Write([]byte(`{"output":{"task_id":"tripo_task_7"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/tasks/tripo_task_7":
			_, _ = w.Write([]byte(`{"output":{"task_status":"SUCCEEDED","model_url":"https://oss.example/chair.glb"},"usage":{"count":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer dsServer.Close()

	// 1. signRequest attaches Bearer ONLY to same-origin DashScope URLs and never to external OSS URLs.
	credCtx := jsplugin.CredentialContext{BaseURL: dsServer.URL, APIKey: "sk-ds-test"}
	sameOriginSign, err := plugin.CallSignRequest(t.Context(), credCtx, http.MethodPost, dsServer.URL+"/api/v1/services/aigc/multimodal-generation/generation", nil, "")
	require.NoError(t, err)
	assert.Equal(t, "Bearer sk-ds-test", sameOriginSign.Headers["Authorization"])

	ossSign, err := plugin.CallSignRequest(t.Context(), credCtx, http.MethodGet, allowedOSSAudioURL, nil, "")
	require.NoError(t, err)
	assert.Empty(t, ossSign.Headers)

	// 2. TTS chain: DashScope JSON -> chained GET OSS (HTTPS allowlisted, without Authorization) -> binary audio.
	ttsFirst, err := plugin.CallConvertRequest(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/speech"}, jsplugin.ConvertInput{
		Path:  "/v1/audio/speech",
		Model: "qwen3-tts-flash",
		Body:  []byte(`{"input":"hello","voice":"alloy","response_format":"mp3"}`),
	})
	require.NoError(t, err)
	dsReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, dsServer.URL+ttsFirst.Path, bytes.NewReader(ttsFirst.Body))
	require.NoError(t, err)
	dsReq.Header.Set("Content-Type", "application/json")
	for k, v := range sameOriginSign.Headers {
		dsReq.Header.Set(k, v)
	}
	dsResp, err := dsServer.Client().Do(dsReq)
	require.NoError(t, err)
	dsRaw, err := io.ReadAll(dsResp.Body)
	dsResp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, "Bearer sk-ds-test", dsSawAuth)

	ttsNext, upErr, err := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/speech", State: ttsFirst.State}, dsResp.StatusCode, map[string]string{"Content-Type": "application/json"}, dsRaw)
	require.NoError(t, err)
	require.Nil(t, upErr)
	require.NotNil(t, ttsNext.Next)
	assert.Equal(t, allowedOSSAudioURL, ttsNext.Next.URL)

	ttsFinal, upErr, err := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/speech", State: ttsNext.State}, http.StatusOK, map[string]string{"Content-Type": "audio/mpeg"}, audioBytes)
	require.NoError(t, err)
	require.Nil(t, upErr)
	assert.Equal(t, "audio/mpeg", ttsFinal.ContentType)
	assert.Equal(t, audioBytes, ttsFinal.Body)

	// 2b. HTTP Aliyun OSS audio URLs (default or :80) are accepted and upgraded to HTTPS; signRequest omits Authorization.
	for _, tc := range []struct {
		name  string
		inURL string
		want  string
	}{
		{
			name:  "http default port upgraded to https",
			inURL: "http://dashscope-result-bj.oss-cn-beijing.aliyuncs.com/audio.mp3?Signature=abc",
			want:  allowedOSSAudioURL,
		},
		{
			name:  "http explicit port 80 upgraded and stripped",
			inURL: "http://dashscope-result-bj.oss-cn-beijing.aliyuncs.com:80/audio.mp3?Signature=abc",
			want:  allowedOSSAudioURL,
		},
		{
			name:  "https explicit port 443 normalized",
			inURL: "https://dashscope-result-bj.oss-cn-beijing.aliyuncs.com:443/audio.mp3?Signature=abc",
			want:  allowedOSSAudioURL,
		},
	} {
		upgraded, upErr, callErr := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/speech", State: ttsFirst.State}, http.StatusOK, map[string]string{"Content-Type": "application/json"}, []byte(`{"output":{"audio":{"data":"","url":"`+tc.inURL+`"}}}`))
		require.NoError(t, callErr, tc.name)
		require.Nil(t, upErr, tc.name)
		require.NotNil(t, upgraded.Next, tc.name)
		assert.Equal(t, tc.want, upgraded.Next.URL, tc.name)

		prodSign, signErr := plugin.CallSignRequest(t.Context(), jsplugin.CredentialContext{BaseURL: "https://dashscope.aliyuncs.com", APIKey: "sk-ds-prod"}, http.MethodGet, upgraded.Next.URL, nil, "")
		require.NoError(t, signErr, tc.name)
		assert.Empty(t, prodSign.Headers, tc.name)
	}

	// 2c. Chained audioUrl SSRF guard rejects non-Aliyun-OSS hosts, IP literals, non-standard ports, credentials, and other schemes.
	for _, badURL := range []string{
		"http://127.0.0.1/audio.mp3",
		"https://169.254.169.254/latest/meta-data",
		"http://evil.com/audio.mp3",
		"http://dashscope-result-bj.oss-cn-beijing.aliyuncs.com:8080/audio.mp3",
		"http://dashscope-result-bj.oss-cn-beijing.aliyuncs.com:443/audio.mp3",
		"https://dashscope-result-bj.oss-cn-beijing.aliyuncs.com:80/audio.mp3",
		"https://aliyuncs.com.evil.com/audio.mp3",
		"https://dashscope-result-bj.oss-cn-beijing.aliyuncs.com/\\u0000audio.mp3",
		"https://dashscope-result-bj.oss-cn-beijing.aliyuncs.com/\\u001faudio.mp3",
		"https://dashscope-result-bj.oss-cn-beijing.aliyuncs.com/\\u007faudio.mp3",
		"https://user:pass@dashscope-result-bj.oss-cn-beijing.aliyuncs.com/audio.mp3",
		"file:///etc/passwd",
		`https://dashscope-result-bj.oss-cn-beijing.aliyuncs.com\\@evil.com/audio.mp3`,
	} {
		_, ssrfErr, callErr := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/speech", State: ttsFirst.State}, http.StatusOK, map[string]string{"Content-Type": "application/json"}, []byte(`{"output":{"audio":{"url":"`+badURL+`"}}}`))
		require.NoError(t, callErr, badURL)
		require.NotNil(t, ssrfErr, badURL)
		assert.Equal(t, http.StatusBadGateway, ssrfErr.Status, badURL)
		assert.Contains(t, ssrfErr.Message, "disallowed audio download URL", badURL)
	}

	// 2d. qwen-audio-3.1-tts-plus propagates X-New-API-TTS-Billable-Chars from usage.characters and CJK-weighted fallback,
	// including live DashScope payload shape (audio.data == "", http:// audio.url, audio/x-wav download response).
	qwenTtsFirst, err := plugin.CallConvertRequest(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/speech"}, jsplugin.ConvertInput{
		Path:  "/v1/audio/speech",
		Model: "qwen-audio-3.1-tts-plus",
		Body:  []byte(`{"input":"你好hi","instruction":"快","response_format":"mp3"}`),
	})
	require.NoError(t, err)

	qwenNextExplicit, upErr, err := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/speech", State: qwenTtsFirst.State}, http.StatusOK, map[string]string{"Content-Type": "application/json"}, []byte(`{"output":{"audio":{"data":"","url":"http://dashscope-result-bj.oss-cn-beijing.aliyuncs.com/prod/qwen3-tts/out.wav?Signature=abc"}},"usage":{"characters":42}}`))
	require.NoError(t, err)
	require.Nil(t, upErr)
	require.NotNil(t, qwenNextExplicit.Next)
	assert.Equal(t, "https://dashscope-result-bj.oss-cn-beijing.aliyuncs.com/prod/qwen3-tts/out.wav?Signature=abc", qwenNextExplicit.Next.URL)

	wavBytes := []byte("RIFF\x24\x00\x00\x00WAVEfmt ")
	qwenFinalExplicit, upErr, err := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/speech", State: qwenNextExplicit.State}, http.StatusOK, map[string]string{"Content-Type": "audio/x-wav"}, wavBytes)
	require.NoError(t, err)
	require.Nil(t, upErr)
	assert.Equal(t, "audio/x-wav", qwenFinalExplicit.ContentType)
	assert.Equal(t, wavBytes, qwenFinalExplicit.Body)
	assert.Equal(t, "42", qwenFinalExplicit.Headers["X-New-API-TTS-Billable-Chars"])

	qwenNextFallback, upErr, err := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/speech", State: qwenTtsFirst.State}, http.StatusOK, map[string]string{"Content-Type": "application/json"}, []byte(`{"output":{"audio":{"data":"","url":"http://dashscope-result-bj.oss-cn-beijing.aliyuncs.com/audio.mp3?Signature=abc"}}}`))
	require.NoError(t, err)
	require.Nil(t, upErr)
	require.NotNil(t, qwenNextFallback.Next)
	assert.Equal(t, allowedOSSAudioURL, qwenNextFallback.Next.URL)
	qwenFinalFallback, upErr, err := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/speech", State: qwenNextFallback.State}, http.StatusOK, map[string]string{"Content-Type": "audio/x-wav"}, wavBytes)
	require.NoError(t, err)
	require.Nil(t, upErr)
	assert.Equal(t, "audio/x-wav", qwenFinalFallback.ContentType)
	// "你好hi" (2*2 + 2) + instruction "快" (2) = 8 billable chars.
	assert.Equal(t, "8", qwenFinalFallback.Headers["X-New-API-TTS-Billable-Chars"])

	// 3. ASR transcription emits duration usage ONLY when upstream reports explicit duration, never fabricates tokens, and honors response_format.
	asrReq, err := plugin.CallConvertRequest(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/transcriptions"}, jsplugin.ConvertInput{
		Path:  "/v1/audio/transcriptions",
		Model: "qwen3-asr-flash",
		Form: &jsplugin.RequestForm{
			Fields: map[string][]string{"language": {"zh"}},
			Files:  []jsplugin.RequestFile{{Field: "file", Filename: "clip.mp3", ContentType: "audio/mpeg", Size: 32000}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "/compatible-mode/v1/chat/completions", asrReq.Path)
	var asrPayload struct {
		Messages []struct {
			Content []struct {
				InputAudio struct {
					Data map[string]any `json:"data"`
				} `json:"input_audio"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, common.Unmarshal(asrReq.Body, &asrPayload))
	require.Len(t, asrPayload.Messages, 1)
	require.Len(t, asrPayload.Messages[0].Content, 1)
	assert.Equal(t, "file", asrPayload.Messages[0].Content[0].InputAudio.Data["$file"])
	assert.Equal(t, "dataUrl", asrPayload.Messages[0].Content[0].InputAudio.Data["encoding"])

	asrFinal, upErr, err := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/transcriptions", State: asrReq.State}, http.StatusOK, map[string]string{"Content-Type": "application/json"}, []byte(`{"choices":[{"message":{"content":"你好世界","annotations":[{"type":"audio_info","language":"zh","duration":12.4}]}}]}`))
	require.NoError(t, err)
	require.Nil(t, upErr)
	var asrOut struct {
		Text     string `json:"text"`
		Language string `json:"language"`
		Usage    struct {
			Type         string  `json:"type"`
			Seconds      float64 `json:"seconds"`
			PromptTokens int     `json:"prompt_tokens"`
			TotalTokens  int     `json:"total_tokens"`
		} `json:"usage"`
	}
	require.NoError(t, common.Unmarshal(asrFinal.Body, &asrOut))
	assert.Equal(t, "你好世界", asrOut.Text)
	assert.Equal(t, "zh", asrOut.Language)
	assert.Equal(t, "duration", asrOut.Usage.Type)
	assert.Equal(t, 12.4, asrOut.Usage.Seconds)
	assert.Equal(t, 0, asrOut.Usage.PromptTokens, "must not fabricate prompt_tokens")
	assert.Equal(t, 0, asrOut.Usage.TotalTokens, "must not fabricate total_tokens")

	// When upstream omits explicit audio duration or sends non-numeric boolean true, usage must be omitted.
	for _, payload := range []string{
		`{"choices":[{"message":{"content":"hello"}}],"usage":{"prompt_tokens":500,"total_tokens":510}}`,
		`{"choices":[{"message":{"content":"hello"}}],"usage":{"audio_duration":true},"duration":true}`,
	} {
		asrNoDur, upErr, err := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/transcriptions", State: asrReq.State}, http.StatusOK, map[string]string{"Content-Type": "application/json"}, []byte(payload))
		require.NoError(t, err)
		require.Nil(t, upErr)
		var asrNoDurOut map[string]any
		require.NoError(t, common.Unmarshal(asrNoDur.Body, &asrNoDurOut))
		assert.Equal(t, "hello", asrNoDurOut["text"])
		_, hasUsage := asrNoDurOut["usage"]
		assert.False(t, hasUsage)
	}

	// response_format honors text, srt, vtt, verbose_json and emits X-New-API-STT-Duration-Seconds for non-JSON formats [P1-15].
	for _, tc := range []struct {
		format, wantCT, wantSubstr, wantDurHeader string
	}{
		{"text", "text/plain; charset=utf-8", "你好世界", "12.4"},
		{"srt", "text/plain; charset=utf-8", "00:00:00,000 --> 00:00:12,400", "12.4"},
		{"vtt", "text/vtt; charset=utf-8", "WEBVTT", "12.4"},
		{"verbose_json", "application/json", `"task":"transcribe"`, ""},
	} {
		fmtReq, fmtErr := plugin.CallConvertRequest(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/transcriptions"}, jsplugin.ConvertInput{
			Path:  "/v1/audio/transcriptions",
			Model: "qwen3-asr-flash",
			Form: &jsplugin.RequestForm{
				Fields: map[string][]string{"response_format": {tc.format}},
				Files:  []jsplugin.RequestFile{{Field: "file", Filename: "clip.mp3", ContentType: "audio/mpeg", Size: 1024}},
			},
		})
		require.NoError(t, fmtErr, tc.format)
		fmtResp, fmtUpErr, fmtCallErr := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/transcriptions", State: fmtReq.State}, http.StatusOK, map[string]string{"Content-Type": "application/json"}, []byte(`{"choices":[{"message":{"content":"你好世界","annotations":[{"type":"audio_info","language":"zh","duration":12.4}]}}]}`))
		require.NoError(t, fmtCallErr, tc.format)
		require.Nil(t, fmtUpErr, tc.format)
		assert.Equal(t, tc.wantCT, fmtResp.ContentType, tc.format)
		assert.Contains(t, string(fmtResp.Body), tc.wantSubstr, tc.format)
		assert.Equal(t, tc.wantDurHeader, fmtResp.Headers["X-New-API-STT-Duration-Seconds"], tc.format)

		// Without upstream duration, header must remain absent so host falls back to file-header estimation.
		noDurResp, noDurUpErr, noDurCallErr := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/transcriptions", State: fmtReq.State}, http.StatusOK, map[string]string{"Content-Type": "application/json"}, []byte(`{"choices":[{"message":{"content":"你好世界"}}]}`))
		require.NoError(t, noDurCallErr, tc.format)
		require.Nil(t, noDurUpErr, tc.format)
		assert.Empty(t, noDurResp.Headers["X-New-API-STT-Duration-Seconds"], tc.format)
	}

	// 3b. [P1-20] convertTtsRequest strictly binds upstream body.model to requested model and rejects incompatible cloned-voice prefixes.
	for _, tc := range []struct {
		model, voice string
	}{
		{"qwen3-tts-flash", "cosyvoice-v3.5-flash-custom"},
		{"qwen3-tts-flash", "qwen3-tts-vc-myvoice"},
		{"cosyvoice-v3.5-flash", "qwen3-tts-vc-myvoice"},
		{"qwen-audio-3.1-tts-plus", "cosyvoice-v3.5-flash-custom"},
	} {
		_, err = plugin.CallConvertRequest(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/speech"}, jsplugin.ConvertInput{
			Path:  "/v1/audio/speech",
			Model: tc.model,
			Body:  []byte(`{"input":"hello","voice":"` + tc.voice + `"}`),
		})
		require.Error(t, err, "incompatible voice %q on model %q must be rejected", tc.voice, tc.model)
	}
	// [P2-23] cosyvoice-v3.5-* fails fast on empty or OpenAI preset voices and requires a custom voice ID.
	for _, badVoice := range []string{"", "alloy", "echo", "fable", "onyx", "nova", "shimmer", "coral"} {
		_, err = plugin.CallConvertRequest(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/speech"}, jsplugin.ConvertInput{
			Path:  "/v1/audio/speech",
			Model: "cosyvoice-v3.5-flash",
			Body:  []byte(`{"input":"hello","voice":"` + badVoice + `"}`),
		})
		require.Error(t, err, "cosyvoice-v3.5-flash must reject empty/preset voice %q", badVoice)
		assert.Contains(t, err.Error(), "custom voice ID")
	}
	cosyCustomReq, err := plugin.CallConvertRequest(t.Context(), jsplugin.HookContext{BaseURL: dsServer.URL, Path: "/v1/audio/speech"}, jsplugin.ConvertInput{
		Path:  "/v1/audio/speech",
		Model: "cosyvoice-v3.5-flash",
		Body:  []byte(`{"input":"hello","voice":"cosyvoice-v3.5-flash-myvoice"}`),
	})
	require.NoError(t, err)
	var cosyPayload map[string]any
	require.NoError(t, common.Unmarshal(cosyCustomReq.Body, &cosyPayload))
	assert.Equal(t, "cosyvoice-v3.5-flash", cosyPayload["model"])
	assert.Equal(t, "/api/v1/services/audio/tts/SpeechSynthesizer", cosyCustomReq.Path)
	assert.Equal(t, "cosyvoice-v3.5-flash-myvoice", cosyPayload["input"].(map[string]any)["voice"])

	// 4. Task part: Tripo 3D submit + poll.
	subCtx := map[string]any{
		"baseUrl":       dsServer.URL,
		"apiKey":        "sk-ds-test",
		"model":         "tripo-h3.1",
		"upstreamModel": "Tripo/Tripo-H3.1",
		"requestBody":   map[string]any{"input": map[string]any{"prompt": "wooden chair"}},
	}
	status, subBody := executeDescriptorHTTP(t, dsServer.Client(), callPluginMap(t, plugin, "buildSubmitRequest", subCtx))
	require.Equal(t, http.StatusOK, status)
	parsed3D := callPluginMap(t, plugin, "parseSubmitResponse", subCtx, map[string]any{"status": status, "body": subBody})
	assert.Equal(t, "tripo_task_7", parsed3D["taskId"])

	qCtx := map[string]any{"baseUrl": dsServer.URL, "apiKey": "sk-ds-test", "taskId": "tripo_task_7"}
	status, pollBody := executeDescriptorHTTP(t, dsServer.Client(), callPluginMap(t, plugin, "buildQueryRequest", qCtx))
	require.Equal(t, http.StatusOK, status)
	res3D := callPluginMap(t, plugin, "parseTaskResult", qCtx, pollBody)
	assert.Equal(t, "SUCCESS", res3D["status"])
	assert.Equal(t, "https://oss.example/chair.glb", res3D["url"])
	usage3D := callPluginMap(t, plugin, "extractUsageOnComplete", map[string]any{"model": "tripo-h3.1"}, res3D, pollBody)
	assert.Equal(t, float64(1), usage3D["count"])
	for _, tc := range []struct {
		output  map[string]any
		success bool
	}{
		{map[string]any{"model_urls": map[string]any{}, "render_urls": []any{}}, false},
		{map[string]any{"render_urls": []any{"https://oss.example/view.png"}}, false},
		{map[string]any{"results": []any{nil, map[string]any{"url": "https://oss.example/chair.glb"}}}, true},
		{map[string]any{"model_urls": map[string]any{"glb": "https://oss.example/chair.glb"}}, true},
	} {
		tc.output["task_status"] = "SUCCEEDED"
		body := map[string]any{"output": tc.output}
		res := callPluginMap(t, plugin, "parseTaskResult", qCtx, body)
		if !tc.success {
			assert.Equal(t, "FAILURE", res["status"])
			assert.NotContains(t, res, "url")
			continue
		}
		assert.Equal(t, "SUCCESS", res["status"])
		assert.Equal(t, "https://oss.example/chair.glb", res["url"])
		assert.Equal(t, float64(1), callPluginMap(t, plugin, "extractUsageOnComplete", subCtx, res, body)["count"])
	}
}

func TestShanhaiWanPluginOpenAPIVideoContract(t *testing.T) {
	plugin, found := jsplugin.DefaultRegistry.Generation().Get("shanhai-wan")
	require.True(t, found)

	var receivedSubmit map[string]any
	var receivedIdempotencyKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/open/v1/videos/generations":
			receivedIdempotencyKey = r.Header.Get("Idempotency-Key")
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, common.Unmarshal(raw, &receivedSubmit))
			_, _ = w.Write([]byte(`{"id":"sh_vid_42"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/open/v1/videos/generations/sh_vid_42":
			_, _ = w.Write([]byte(`{"id":"sh_vid_42","status":"succeeded","duration":8,"resolution":"720P","content":{"video_url":"https://cdn.shanhaix.com/out.mp4"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	submitCtx := map[string]any{
		"baseUrl":       server.URL,
		"apiKey":        "sh-secret",
		"model":         "wan3.0-video",
		"upstreamModel": "wan-3.0",
		"requestBody": map[string]any{
			"prompt":         "dragon soaring over clouds",
			"duration":       10,
			"resolution":     "1080p",
			"ratio":          "16:9",
			"first_frame":    "https://cdn.example/frame.png",
			"generate_audio": true,
		},
	}
	status, submitResp := executeDescriptorHTTP(t, server.Client(), callPluginMap(t, plugin, "buildSubmitRequest", submitCtx))
	require.Equal(t, http.StatusOK, status)
	assert.NotEmpty(t, receivedIdempotencyKey)
	assert.Equal(t, "wan-3.0", receivedSubmit["model"])
	assert.Equal(t, "10", receivedSubmit["duration"])
	assert.Equal(t, "1080P", receivedSubmit["resolution"])
	assert.Equal(t, "https://cdn.example/frame.png", receivedSubmit["firstFrame"])
	for _, tc := range []struct {
		input, output string
		ref           any
		reject        bool
	}{
		{"first_frame", "firstFrame", "https://cdn.example/first.png", false},
		{"ref_videos", "refVideos", []any{"https://cdn.example/clip.mp4"}, false},
		{"ref_images", "refImages", []any{"https://cdn.example/reference.png"}, false},
		{"first_frame", "firstFrame", "asset://first", true},
		{"ref_videos", "refVideos", []any{"asset://clip"}, true},
		{"ref_images", "refImages", []any{"asset://reference"}, true},
	} {
		ctx := maps.Clone(submitCtx)
		ctx["requestBody"] = map[string]any{"prompt": "animate", tc.input: tc.ref}
		if tc.reject {
			_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", ctx)
			require.Error(t, err, "shanhai-wan must reject asset:// in %s", tc.input)
			_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
				"model": "wan3.0-video",
				"body":  map[string]any{"kind": "json", "value": map[string]any{"prompt": "animate", tc.input: tc.ref}},
			})
			require.Error(t, err, "decodeRequest must reject asset:// in %s", tc.input)
			continue
		}
		submit := callPluginMap(t, plugin, "buildSubmitRequest", ctx)
		assert.Equal(t, tc.ref, submit["body"].(map[string]any)[tc.output])
	}
	assert.Equal(t, true, receivedSubmit["generateAudio"])

	parsed := callPluginMap(t, plugin, "parseSubmitResponse", submitCtx, map[string]any{"status": status, "body": submitResp})
	assert.Equal(t, "sh_vid_42", parsed["taskId"])

	queryCtx := map[string]any{"baseUrl": server.URL + "/api/v3", "apiKey": "sh-secret", "taskId": "sh_vid_42"}
	status, pollResp := executeDescriptorHTTP(t, server.Client(), callPluginMap(t, plugin, "buildQueryRequest", queryCtx))
	require.Equal(t, http.StatusOK, status)
	pollRes := callPluginMap(t, plugin, "parseTaskResult", queryCtx, pollResp)
	assert.Equal(t, "SUCCESS", pollRes["status"])
	assert.Equal(t, "https://cdn.shanhaix.com/out.mp4", pollRes["url"])

	// duration: -1 reserves maximum allowed length (30s) and settles actual duration (8s).
	reserved := callPluginMap(t, plugin, "extractUsage", map[string]any{"requestBody": map[string]any{"duration": -1, "resolution": "720p"}})
	assert.Equal(t, float64(30), reserved["seconds"])
	assert.Equal(t, "720P", reserved["resolution"])
	settled := callPluginMap(t, plugin, "extractUsageOnComplete", map[string]any{"model": "wan3.0-video"}, pollRes, pollResp)
	assert.Equal(t, float64(8), settled["seconds"])
	assert.Equal(t, "720P", settled["resolution"])

	contentReq := callPluginMap(t, plugin, "buildContentRequest", map[string]any{
		"artifactKey":   "video",
		"data":          pollResp,
		"clientRequest": map[string]any{"method": "GET"},
	})
	assert.Equal(t, "https://cdn.shanhaix.com/out.mp4", contentReq["url"])
	assert.Equal(t, true, contentReq["credentialless"])

	// Out-of-schema resolution and fractional duration must be rejected.
	_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
		"baseUrl":     server.URL,
		"apiKey":      "sh-secret",
		"model":       "wan3.0-video",
		"requestBody": map[string]any{"prompt": "bad res", "resolution": "4K"},
	})
	require.Error(t, err)

	_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
		"baseUrl":     server.URL,
		"apiKey":      "sh-secret",
		"model":       "wan3.0-video",
		"requestBody": map[string]any{"prompt": "fractional", "duration": 5.5},
	})
	require.Error(t, err)

	// Reference video reserves maximum allowed duration (30s) in extractUsage.
	refReserved := callPluginMap(t, plugin, "extractUsage", map[string]any{
		"requestBody": map[string]any{"prompt": "edit clip", "duration": 5, "resolution": "720p", "refVideos": []any{"https://cdn.example/ref.mp4"}},
	})
	assert.Equal(t, float64(30), refReserved["seconds"])

	// Terminal succeeded status without output URL must return UNKNOWN (never IN_PROGRESS).
	missingURL := callPluginMap(t, plugin, "parseTaskResult", queryCtx, map[string]any{
		"id": "sh_vid_42", "status": "succeeded",
	})
	assert.Equal(t, "UNKNOWN", missingURL["status"])
	assert.Contains(t, missingURL["reason"], "without output url")

	// Multipart /v1/videos parses generate_audio="false" as boolean false (never Boolean("false") === true).
	mpShVal, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
		"model": "wan3.0-video",
		"body": map[string]any{
			"kind":   "multipart",
			"fields": map[string][]string{"prompt": {"dragon"}, "duration": {"5"}, "resolution": {"720p"}, "generate_audio": {"false"}},
			"files":  []any{},
		},
	})
	require.NoError(t, err)
	mpShBytes, err := common.Marshal(mpShVal)
	require.NoError(t, err)
	var mpShDecoded map[string]any
	require.NoError(t, common.Unmarshal(mpShBytes, &mpShDecoded))
	mpShDesc := callPluginMap(t, plugin, "buildSubmitRequest", map[string]any{
		"baseUrl":       server.URL,
		"apiKey":        "sh-secret",
		"model":         "wan3.0-video",
		"upstreamModel": "wan-3.0",
		"requestBody":   mpShDecoded["requestBody"],
	})
	assert.Equal(t, false, mpShDesc["body"].(map[string]any)["generateAudio"])

	// [P2-31] Omitted resolution reserves 1080P, req.size WxH maps resolution+ratio, and decodeRequest derives action from media presence.
	omittedUsage := callPluginMap(t, plugin, "extractUsage", map[string]any{
		"requestBody": map[string]any{"prompt": "sunset"},
	})
	assert.Equal(t, "1080P", omittedUsage["resolution"])

	for _, tc := range []struct {
		size, wantRes, wantRatio string
	}{
		{"1920x1080", "1080P", "16:9"},
		{"1280x720", "720P", "16:9"},
		{"832x480", "480P", "16:9"},
		{"960x960", "720P", "1:1"},
	} {
		szCtx := map[string]any{
			"baseUrl": server.URL, "apiKey": "sh-secret",
			"model": "wan3.0-video", "upstreamModel": "wan-3.0",
			"requestBody": map[string]any{"prompt": "sunset", "size": tc.size},
		}
		szDesc := callPluginMap(t, plugin, "buildSubmitRequest", szCtx)
		szBody := szDesc["body"].(map[string]any)
		assert.Equal(t, tc.wantRes, szBody["resolution"], tc.size)
		assert.Equal(t, tc.wantRatio, szBody["ratio"], tc.size)
		szUsage := callPluginMap(t, plugin, "extractUsage", szCtx)
		assert.Equal(t, tc.wantRes, szUsage["resolution"], tc.size)
	}

	i2vVal, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
		"model": "wan3.0-video",
		"body":  map[string]any{"kind": "json", "value": map[string]any{"prompt": "animate", "first_frame": "https://cdn.example/f.png"}},
	})
	require.NoError(t, err)
	i2vBytes, err := common.Marshal(i2vVal)
	require.NoError(t, err)
	var i2vDecoded map[string]any
	require.NoError(t, common.Unmarshal(i2vBytes, &i2vDecoded))
	assert.Equal(t, "image_to_video", i2vDecoded["action"])

	t2vVal, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
		"model": "wan3.0-video",
		"body":  map[string]any{"kind": "json", "value": map[string]any{"prompt": "sunset"}},
	})
	require.NoError(t, err)
	t2vBytes, err := common.Marshal(t2vVal)
	require.NoError(t, err)
	var t2vDecoded map[string]any
	require.NoError(t, common.Unmarshal(t2vBytes, &t2vDecoded))
	assert.Equal(t, "text_to_video", t2vDecoded["action"])

	// [P2-25] extractUsageOnComplete settles >30s up to 3600s, sums input+output video durations, and rejects boolean true.
	longShanhai := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "wan3.0-video"},
		map[string]any{},
		map[string]any{"duration": 45, "resolution": "1080P"},
	)
	assert.Equal(t, float64(45), longShanhai["seconds"])
	assert.Equal(t, "1080P", longShanhai["resolution"])

	sumShanhai := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "wan3.0-video"},
		map[string]any{},
		map[string]any{"usage": map[string]any{"input_video_duration": 20, "output_video_duration": 15, "SR": 1080}},
	)
	assert.Equal(t, float64(35), sumShanhai["seconds"])
	assert.Equal(t, "1080P", sumShanhai["resolution"])

	boolShanhai := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "wan3.0-video"},
		map[string]any{},
		map[string]any{"duration": true},
	)
	assert.Empty(t, boolShanhai)

	// [P1-11] Reference-video task persists state.hasReferenceVideo=true in parseSubmitResponse and retains 30s
	// reservation (returns {}) when upstream omits input_video_duration (absent, null, or "").
	refSubmitCtx := map[string]any{
		"baseUrl":       server.URL,
		"apiKey":        "sh-secret",
		"model":         "wan3.0-video",
		"upstreamModel": "wan-3.0",
		"requestBody": map[string]any{
			"prompt":    "restyle clip",
			"duration":  5,
			"refVideos": []any{"https://cdn.example/ref.mp4"},
		},
	}
	refParsed := callPluginMap(t, plugin, "parseSubmitResponse", refSubmitCtx, map[string]any{
		"status": http.StatusOK,
		"body":   map[string]any{"id": "sh_ref_99"},
	})
	refState, ok := refParsed["state"].(map[string]any)
	require.True(t, ok, "parseSubmitResponse must persist state for reference-video tasks")
	assert.Equal(t, true, refState["hasReferenceVideo"])

	for _, incompleteBody := range []map[string]any{
		{"id": "sh_ref_99", "status": "succeeded", "duration": 8, "resolution": "720P"},
		{"id": "sh_ref_99", "status": "succeeded", "duration": 8, "input_video_duration": nil, "resolution": "720P"},
		{"id": "sh_ref_99", "status": "succeeded", "duration": 8, "usage": map[string]any{"input_video_duration": "", "output_video_duration": 8}},
	} {
		retained := callPluginMap(t, plugin, "extractUsageOnComplete",
			map[string]any{"model": "wan3.0-video", "state": refState},
			map[string]any{"status": "SUCCESS"},
			incompleteBody,
		)
		assert.Empty(t, retained, "reference video without input duration keeps the reservation: %v", incompleteBody)
	}
	refComplete := callPluginMap(t, plugin, "extractUsageOnComplete",
		map[string]any{"model": "wan3.0-video", "state": refState},
		map[string]any{"status": "SUCCESS"},
		map[string]any{"duration": 8, "input_video_duration": 14, "resolution": "720P"},
	)
	assert.Equal(t, float64(22), refComplete["seconds"])
	assert.Equal(t, "720P", refComplete["resolution"])

	for _, source := range []string{"usage", "metadata"} {
		nested := map[string]any{"input_video_duration": 2, "output_video_duration": 3, "SR": 720}
		root := map[string]any{"SR": 720}
		body := map[string]any{source: root, "data": map[string]any{source: nested}}
		task := map[string]any{"model": "wan3.0-video", "state": refState}
		expected := map[string]any{"seconds": float64(5), "resolution": "720P"}
		assert.Equal(t, expected, callPluginMap(t, plugin, "extractUsageOnComplete", task, map[string]any{}, body))
		root["input_video_duration"] = "2"
		delete(nested, "input_video_duration")
		assert.Equal(t, expected, callPluginMap(t, plugin, "extractUsageOnComplete", task, map[string]any{}, body))
		nested["input_video_duration"] = 1
		assert.Empty(t, callPluginMap(t, plugin, "extractUsageOnComplete", task, map[string]any{}, body))
	}

	// [P1-2 plugin leg] shanhai-wan rejects non-empty or non-object extra_body with 400 in decodeRequest and buildSubmitRequest.
	for _, spoofExtra := range []any{
		map[string]any{"duration": 30},
		map[string]any{"size": "2K"},
		map[string]any{"input": map[string]any{"prompt": "spoof"}},
		map[string]any{"unsupported_key": true},
		"not-an-object",
		[]any{"bad"},
	} {
		_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "wan3.0-video",
			"body":  map[string]any{"kind": "json", "value": map[string]any{"prompt": "sunset", "extra_body": spoofExtra}},
		})
		require.Error(t, err, "decodeRequest must reject extra_body=%v", spoofExtra)

		_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
			"baseUrl": server.URL, "apiKey": "sh-secret", "model": "wan3.0-video",
			"requestBody": map[string]any{"prompt": "sunset", "extra_body": spoofExtra},
		})
		require.Error(t, err, "buildSubmitRequest must reject extra_body=%v", spoofExtra)
	}

	// [P2-14] decodeRequest requires non-empty prompt (matching buildSubmitRequest) and strictly validates generate_audio / generateAudio.
	for _, missingPromptBody := range []map[string]any{
		{},
		{"prompt": "   "},
	} {
		_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "wan3.0-video",
			"body":  map[string]any{"kind": "json", "value": missingPromptBody},
		})
		require.Error(t, err, "decodeRequest must reject missing/empty prompt: %v", missingPromptBody)
	}

	for _, badAudioBody := range []map[string]any{
		{"prompt": "sunset", "generate_audio": "false"},
		{"prompt": "sunset", "generateAudio": "true"},
		{"prompt": "sunset", "generate_audio": 1},
		{"prompt": "sunset", "generate_audio": 0},
		{"prompt": "sunset", "parameters": map[string]any{"generate_audio": "false"}},
		{"prompt": "sunset", "generate_audio": true, "generateAudio": false},
	} {
		_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "wan3.0-video",
			"body":  map[string]any{"kind": "json", "value": badAudioBody},
		})
		require.Error(t, err, "JSON decodeRequest must reject invalid/conflicting generate_audio: %v", badAudioBody)
	}

	// JSON null on generate_audio / generateAudio is treated as omitted rather than coerced to false.
	nullAudioVal, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
		"model": "wan3.0-video",
		"body":  map[string]any{"kind": "json", "value": map[string]any{"prompt": "sunset", "generate_audio": nil, "generateAudio": nil}},
	})
	require.NoError(t, err)
	nullAudioBytes, err := common.Marshal(nullAudioVal)
	require.NoError(t, err)
	var nullAudioDecoded map[string]any
	require.NoError(t, common.Unmarshal(nullAudioBytes, &nullAudioDecoded))
	nullAudioDesc := callPluginMap(t, plugin, "buildSubmitRequest", map[string]any{
		"baseUrl": server.URL, "apiKey": "sh-secret", "model": "wan3.0-video",
		"requestBody": nullAudioDecoded["requestBody"],
	})
	_, hasGenerateAudio := nullAudioDesc["body"].(map[string]any)["generateAudio"]
	assert.False(t, hasGenerateAudio, "null generate_audio must be treated as omitted")

	// Forbidden non-HTTP(S)/data schemes (asset://, file://, javascript:, ftp://) must be rejected in decodeRequest and buildSubmitRequest.
	for _, badSchemeURL := range []string{"asset://secret", "file:///etc/passwd", "javascript:alert(1)", "ftp://internal.host/v.mp4"} {
		_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "wan3.0-video",
			"body":  map[string]any{"kind": "json", "value": map[string]any{"prompt": "edit", "input": map[string]any{"video_url": badSchemeURL}}},
		})
		require.Error(t, err, "decodeRequest must reject forbidden scheme %s", badSchemeURL)
	}
}

func TestDolphinPlugins_Slice3Regressions(t *testing.T) {
	// 1. [P1-11] shanhai-wan safe extra_body failover usability vs spoofed/conflicting rejection.
	t.Run("shanhai-wan extra_body safe failover and spoof rejection", func(t *testing.T) {
		plugin, found := jsplugin.DefaultRegistry.Generation().Get("shanhai-wan")
		require.True(t, found)

		// Benign non-billing Wan options + matching non-conflicting overlapping fields succeed.
		okBody := map[string]any{
			"prompt":         "sunset over ocean",
			"duration":       10,
			"resolution":     "720P",
			"ratio":          "16:9",
			"generate_audio": true,
			"extra_body": map[string]any{
				"seed":            42,
				"negative_prompt": "blurry",
				"watermark":       false,
				"prompt_extend":   true,
				"shot_type":       "single",
				"duration":        10,
				"resolution":      "720P",
				"size":            "1280x720",
				"aspect_ratio":    "16:9",
				"generate_audio":  true,
				"audio":           "https://cdn.example/bgm.mp3",
			},
		}
		_, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "wan3.0-video",
			"body":  map[string]any{"kind": "json", "value": okBody},
		})
		require.NoError(t, err)
		desc := callPluginMap(t, plugin, "buildSubmitRequest", map[string]any{
			"baseUrl": "https://nova.shanhaix.com", "apiKey": "sh-key", "model": "wan3.0-video",
			"requestBody": okBody,
		})
		assert.Equal(t, "720P", desc["body"].(map[string]any)["resolution"])
		assert.Equal(t, "10", desc["body"].(map[string]any)["duration"])

		for _, k := range []string{"seed", "negative_prompt", "watermark", "prompt_extend", "shot_type", "extra_body"} {
			assert.NotContains(t, desc["body"], k)
		}
		fields := map[string][]string{
			"prompt": {"test"}, "duration": {"5"}, "resolution": {"720P"},
			"watermark": {"false"}, "extra_body": {`{"seed":0,"watermark":false,"prompt_extend":"false"}`},
		}
		decoded, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "wan3.0-video", "body": map[string]any{"kind": "multipart", "fields": fields},
		})
		require.NoError(t, err)
		encoded, err := common.Marshal(decoded)
		require.NoError(t, err)
		var intent map[string]any
		require.NoError(t, common.Unmarshal(encoded, &intent))
		intent["baseUrl"] = "https://nova.shanhaix.com"
		sent := callPluginMap(t, plugin, "buildSubmitRequest", intent)
		assert.NotContains(t, sent["body"], "extra_body")
		assert.NotContains(t, sent["body"], "watermark")
		assert.Equal(t, "5", sent["body"].(map[string]any)["duration"])
		usage := callPluginMap(t, plugin, "extractUsage", intent)
		assert.Equal(t, float64(5), usage["seconds"])
		assert.Equal(t, "720P", usage["resolution"])

		// Spoofed/conflicting/proto/forbidden-scheme extra_body still rejected with 400.
		for _, badReq := range []map[string]any{
			{"prompt": "sunset", "duration": 5, "parameters": map[string]any{"duration": 6}},
			{"prompt": "sunset", "seed": 0, "extra_body": map[string]any{"seed": 42}},
			{"prompt": "sunset", "extra_body": map[string]any{"seed": 0, "Seed": 1}},
			{"prompt": "sunset", "extra_body": map[string]any{"watermark": false}, "extraBody": map[string]any{"watermark": true}},
			{"prompt": "sunset", "extra_body": map[string]any{"Resolution": "1080P", "Duration": 15}},
			{"prompt": "sunset", "duration": 5, "extra_body": map[string]any{"duration": 10}},
			{"prompt": "sunset", "resolution": "720P", "extra_body": map[string]any{"resolution": "1080P"}},
			{"prompt": "sunset", "ratio": "16:9", "extra_body": map[string]any{"aspect_ratio": "9:16"}},
			{"prompt": "sunset", "generate_audio": true, "extra_body": map[string]any{"generate_audio": false}},
			{"prompt": "sunset", "extra_body": map[string]any{"quality": "4K"}},
			{"prompt": "sunset", "extra_body": map[string]any{"n": 4}},
			{"prompt": "sunset", "extra_body": map[string]any{"count": 2}},
			{"prompt": "sunset", "extra_body": map[string]any{"audio": "file:///etc/passwd"}},
			{"prompt": "sunset", "extra_body": map[string]any{"__proto__": map[string]any{"polluted": true}}},
			{"prompt": "sunset", "extra_body": map[string]any{"__PROTO__": map[string]any{"polluted": true}}},
			{"prompt": "sunset", "extra_body": map[string]any{"constructor": map[string]any{}}},
			{"prompt": "sunset", "extra_body": map[string]any{"prototype": map[string]any{}}},
		} {
			_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
				"model": "wan3.0-video",
				"body":  map[string]any{"kind": "json", "value": badReq},
			})
			require.Error(t, err, "shanhai-wan decodeRequest must reject %v", badReq)

			_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
				"baseUrl": "https://nova.shanhaix.com", "apiKey": "sh-key", "model": "wan3.0-video",
				"requestBody": badReq,
			})
			require.Error(t, err, "shanhai-wan buildSubmitRequest must reject %v", badReq)
		}
	})

	// 2. [P1-12, P2-7, P2-8] visionular & linkmodel image URL scheme validation, stream: null, and linkmodel GPT_IMAGE_2_DIMENSIONS.
	for _, pluginKey := range []string{"visionular", "linkmodel"} {
		t.Run(pluginKey+" image URL schemes and stream null", func(t *testing.T) {
			plugin, found := jsplugin.DefaultRegistry.Generation().Get(pluginKey)
			require.True(t, found)

			for _, badRef := range []string{"file:///etc/passwd", "javascript:alert(1)", "ftp://internal/a.png", "asset://secret"} {
				_, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_image", "decodeRequest"}, map[string]any{
					"model": "gpt-image-2",
					"body":  map[string]any{"kind": "json", "value": map[string]any{"prompt": "edit", "image": badRef}},
				})
				require.Error(t, err, "%s decodeRequest must reject scheme %s", pluginKey, badRef)

				_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
					"baseUrl": "https://api.example.com", "apiKey": "k", "model": "gpt-image-2",
					"requestBody": map[string]any{"prompt": "edit", "images": []any{map[string]any{"url": badRef}}},
				})
				require.Error(t, err, "%s buildSubmitRequest must reject scheme %s", pluginKey, badRef)
			}

			// Allowed schemes + raw non-scheme base64 + stream: null.
			for _, goodRef := range []string{"https://cdn.example/a.png", "http://cdn.example/a.png", "data:image/png;base64,iVBORw0KGgo=", "iVBORw0KGgoAAAANSUhEUg=="} {
				_, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_image", "decodeRequest"}, map[string]any{
					"model": "gpt-image-2",
					"body":  map[string]any{"kind": "json", "value": map[string]any{"prompt": "edit", "image": goodRef, "stream": nil}},
				})
				require.NoError(t, err, "%s must allow ref %s and stream: null", pluginKey, goodRef)
			}
		})
	}

	t.Run("linkmodel gpt-image-2 canonical ratio billing", func(t *testing.T) {
		plugin, found := jsplugin.DefaultRegistry.Generation().Get("linkmodel")
		require.True(t, found)

		for _, tc := range []struct{ ratio, wantSize, tier string }{
			{"9:16", "720x1280", "1K"},
			{"16:9", "1280x720", "1K"},
			{"21:9", "1792x768", "2K"},
		} {
			desc := callPluginMap(t, plugin, "buildSubmitRequest", map[string]any{
				"baseUrl": "https://api.linkmodel.ai", "apiKey": "k", "model": "gpt-image-2",
				"requestBody": map[string]any{"prompt": "portrait", "aspect_ratio": tc.ratio},
			})
			assert.Equal(t, tc.wantSize, desc["body"].(map[string]any)["size"], "ratio %s must keep its canonical pixel size", tc.ratio)
			usage := callPluginMap(t, plugin, "extractUsage", map[string]any{
				"model": "gpt-image-2", "requestBody": map[string]any{"prompt": "portrait", "aspect_ratio": tc.ratio},
			})
			assert.Equal(t, tc.tier, usage["quality"], tc.ratio)
		}
	})

	// 3. [P1-13, P2-7] qihu360-media Gemini 1K default & quality aliases, JSON null, extra_body.audio URL, multipart extra_body/input, promptless I2V.
	t.Run("qihu360-media Gemini quality normalization and SDK null/multipart/promptless I2V", func(t *testing.T) {
		plugin, found := jsplugin.DefaultRegistry.Generation().Get("qihu360-media")
		require.True(t, found)

		// Omitted size/quality -> 1K; aspect_ratio 16:9 -> 1K; OpenAI aliases mapped consistently.
		for _, tc := range []struct {
			name string
			req  map[string]any
			want string
		}{
			{"omitted defaults to 1K", map[string]any{"prompt": "cat"}, "1K"},
			{"aspect_ratio 16:9 stays 1K", map[string]any{"prompt": "cat", "aspect_ratio": "16:9"}, "1K"},
			{"standard -> 1K", map[string]any{"prompt": "cat", "quality": "standard"}, "1K"},
			{"low -> 1K", map[string]any{"prompt": "cat", "quality": "low"}, "1K"},
			{"medium -> 1K", map[string]any{"prompt": "cat", "quality": "medium"}, "1K"},
			{"auto -> 1K", map[string]any{"prompt": "cat", "quality": "auto"}, "1K"},
			{"hd -> 2K", map[string]any{"prompt": "cat", "quality": "hd"}, "2K"},
			{"high -> 2K", map[string]any{"prompt": "cat", "quality": "high"}, "2K"},
			{"4K -> 4K", map[string]any{"prompt": "cat", "quality": "4K"}, "4K"},
		} {
			usage := callPluginMap(t, plugin, "extractUsage", map[string]any{
				"model": "gemini-3.1-flash-image-preview", "requestBody": tc.req,
			})
			assert.Equal(t, tc.want, usage["quality"], tc.name)
		}

		// Unknown quality token rejected with 400.
		_, err := plugin.Engine.Call(t.Context(), "extractUsage", map[string]any{
			"model":       "gemini-3.1-flash-image-preview",
			"requestBody": map[string]any{"prompt": "cat", "quality": "ultra"},
		})
		require.Error(t, err)

		// stream: null accepted on openai_image.
		_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_image", "decodeRequest"}, map[string]any{
			"model": "gemini-3.1-flash-image-preview",
			"body":  map[string]any{"kind": "json", "value": map[string]any{"prompt": "cat", "stream": nil}},
		})
		require.NoError(t, err)

		// generate_audio: null and extra_body.audio URL accepted on openai_video.
		_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "wan3.0-video",
			"body": map[string]any{"kind": "json", "value": map[string]any{
				"prompt":         "ocean",
				"generate_audio": nil,
				"extra_body":     map[string]any{"audio": "https://cdn.example/bgm.mp3"},
			}},
		})
		require.NoError(t, err)

		// Multipart empty string and JSON-encoded extra_body / input accepted.
		_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_image", "decodeRequest"}, map[string]any{
			"model": "gemini-3.1-flash-image-preview",
			"body": map[string]any{
				"kind":   "multipart",
				"fields": map[string][]string{"prompt": {"cat"}, "extra_body": {""}},
			},
		})
		require.NoError(t, err)

		_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "wan3.0-video",
			"body": map[string]any{
				"kind": "multipart",
				"fields": map[string][]string{
					"extra_body": {`{"seed": 42}`},
					"input":      {`{"prompt": "from multipart input"}`},
				},
			},
		})
		require.NoError(t, err)

		// Promptless media-only I2V accepted on wan3.0-video.
		decodedI2VVal, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "wan3.0-video",
			"body":  map[string]any{"kind": "json", "value": map[string]any{"image_url": "https://cdn.example/frame.png"}},
		})
		require.NoError(t, err)
		i2vBytes, err := common.Marshal(decodedI2VVal)
		require.NoError(t, err)
		var decodedI2V map[string]any
		require.NoError(t, common.Unmarshal(i2vBytes, &decodedI2V))
		assert.Equal(t, "image_to_video", decodedI2V["action"])
	})
}

func TestQwenAudio31ASRAndChemCloudVideoPlugins(t *testing.T) {
	t.Run("dashscope-extra handles qwen-audio-3.1-asr-flash multimodal-generation & token billing", func(t *testing.T) {
		plugin, found := jsplugin.DefaultRegistry.Generation().Get("dashscope-extra")
		require.True(t, found)

		converted, err := plugin.CallConvertRequest(t.Context(), jsplugin.HookContext{
			BaseURL: "https://llm-rx5k4lmcm6ayrex2.cn-beijing.maas.aliyuncs.com",
			Path:    "/v1/audio/transcriptions",
		}, jsplugin.ConvertInput{
			Path:  "/v1/audio/transcriptions",
			Model: "qwen-audio-3.1-asr-flash",
			Form: &jsplugin.RequestForm{
				Fields: map[string][]string{
					"model":           {"qwen-audio-3.1-asr-flash"},
					"language":        {"zh"},
					"prompt":          {"热词上下文"},
					"response_format": {"text"},
				},
				Files: []jsplugin.RequestFile{
					{Field: "file", Filename: "sample.wav", ContentType: "application/octet-stream", Size: 1024},
				},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "/api/v1/services/aigc/multimodal-generation/generation", converted.Path)
		var reqBody map[string]any
		require.NoError(t, common.Unmarshal(converted.Body, &reqBody))
		assert.Equal(t, "qwen-audio-3.1-asr-flash", reqBody["model"])
		params, ok := reqBody["parameters"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "wav", params["format"])
		assert.Equal(t, []any{"zh"}, params["language_hints"])

		// Response conversion extracts output.text + emits internal token billing headers (not duration)
		resp, _, err := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{
			BaseURL: "https://llm-rx5k4lmcm6ayrex2.cn-beijing.maas.aliyuncs.com",
			Path:    "/v1/audio/transcriptions",
			State:   converted.State,
		}, 200, map[string]string{"Content-Type": "application/json"}, []byte(`{"request_id":"r1","output":{"text":"欢迎使用阿里云百炼。","sentences":[{"sentence_id":0,"begin_time":0,"end_time":2400,"text":"欢迎使用阿里云百炼。"}]},"usage":{"duration":3,"input_tokens":150,"output_tokens":12,"total_tokens":162}}`))
		require.NoError(t, err)
		assert.Equal(t, "欢迎使用阿里云百炼。", string(resp.Body))
		assert.Equal(t, "150", resp.Headers["X-New-API-STT-Input-Tokens"])
		assert.Equal(t, "12", resp.Headers["X-New-API-STT-Output-Tokens"])
		assert.Empty(t, resp.Headers["X-New-API-STT-Duration-Seconds"])

		// HTTP 200 error envelope without transcript fields must fail instead of billing empty audio.
		_, hookErr, err := plugin.CallConvertResponse(t.Context(), jsplugin.HookContext{
			BaseURL: "https://llm-rx5k4lmcm6ayrex2.cn-beijing.maas.aliyuncs.com",
			Path:    "/v1/audio/transcriptions",
			State:   converted.State,
		}, 200, map[string]string{"Content-Type": "application/json"}, []byte(`{"code":"InvalidParameter","message":"unsupported audio"}`))
		require.NoError(t, err)
		require.NotNil(t, hookErr)
		assert.Equal(t, 502, hookErr.Status)
		assert.Contains(t, hookErr.Message, "unsupported audio")
	})

	t.Run("chemcloud-video serves kling-4.5-preview and magi-2.0 with resolution/duration bounds and completion overlay", func(t *testing.T) {
		plugin, found := jsplugin.DefaultRegistry.Generation().Get("chemcloud-video")
		require.True(t, found)

		// Decode & submit kling-4.5-preview at 480P, 5s
		decodedVal, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "kling-4.5-preview",
			"body": map[string]any{
				"kind": "json",
				"value": map[string]any{
					"prompt":     "a dog running",
					"resolution": "480p",
					"duration":   5,
					"ratio":      "16:9",
					"image_url":  "https://example.com/frame.png",
				},
			},
		})
		require.NoError(t, err)
		var decoded map[string]any
		b, _ := common.Marshal(decodedVal)
		require.NoError(t, common.Unmarshal(b, &decoded))
		assert.Equal(t, "image_to_video", decoded["action"])

		submitReq, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
			"baseUrl":       "https://apihub.chem-cloud.cn",
			"apiKey":        "sk-test",
			"model":         "kling-4.5-preview",
			"upstreamModel": "kling-4.5-preview",
			"requestBody":   decoded["requestBody"],
		})
		require.NoError(t, err)
		var sreq map[string]any
		sb, _ := common.Marshal(submitReq)
		require.NoError(t, common.Unmarshal(sb, &sreq))
		assert.Equal(t, "https://apihub.chem-cloud.cn/v1/videos", sreq["url"])
		sbody := sreq["body"].(map[string]any)
		assert.Equal(t, "kling-4.5-preview", sbody["model"])
		assert.Equal(t, "480p", sbody["resolution"])
		assert.Equal(t, "5", sbody["seconds"])
		assert.Equal(t, "https://example.com/frame.png", sbody["image"])

		// Reject 480P on magi-2.0 (only 1080P allowed) and reject out-of-range duration
		_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "magi-2.0",
			"body":  map[string]any{"kind": "json", "value": map[string]any{"prompt": "lake", "resolution": "480P"}},
		})
		require.Error(t, err)

		_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "kling-4.5-preview",
			"body":  map[string]any{"kind": "json", "value": map[string]any{"prompt": "lake", "duration": 99}},
		})
		require.Error(t, err)

		// Completion overlays actual seconds & 1920x1080 -> 1080P
		factsVal, err := plugin.Engine.Call(t.Context(), "extractUsageOnComplete",
			map[string]any{"model": "magi-2.0", "upstreamModel": "magi-2.0"},
			map[string]any{"status": "SUCCESS"},
			map[string]any{"id": "vid_1", "status": "completed", "seconds": "10", "size": "1920x1080"},
		)
		require.NoError(t, err)
		var facts map[string]any
		fb, _ := common.Marshal(factsVal)
		require.NoError(t, common.Unmarshal(fb, &facts))
		assert.Equal(t, float64(10), facts["seconds"])
		assert.Equal(t, "1080P", facts["resolution"])

		// Content request proxies same-origin /v1/videos/:id/content with Bearer when no direct URL
		contentVal, err := plugin.Engine.Call(t.Context(), "buildContentRequest", map[string]any{
			"artifactKey":    "video",
			"baseUrl":        "https://apihub.chem-cloud.cn",
			"apiKey":         "sk-test",
			"upstreamTaskId": "vid_1",
			"data":           map[string]any{"id": "vid_1", "status": "completed"},
			"clientRequest":  map[string]any{"method": "GET"},
		})
		require.NoError(t, err)
		var creq map[string]any
		cb, _ := common.Marshal(contentVal)
		require.NoError(t, common.Unmarshal(cb, &creq))
		assert.Equal(t, "https://apihub.chem-cloud.cn/v1/videos/vid_1/content", creq["url"])
		assert.Equal(t, "Bearer sk-test", creq["headers"].(map[string]any)["Authorization"])

		// Multipart audio="false" must decode and submit as false, never Boolean("false") === true.
		mpVal, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "kling-4.5-preview",
			"body": map[string]any{
				"kind": "multipart",
				"fields": map[string][]string{
					"prompt": {"silent ocean"},
					"audio":  {"false"},
				},
			},
		})
		require.NoError(t, err)
		var mpDecoded map[string]any
		mb, _ := common.Marshal(mpVal)
		require.NoError(t, common.Unmarshal(mb, &mpDecoded))
		mpSubmit, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
			"baseUrl":       "https://apihub.chem-cloud.cn",
			"apiKey":        "sk-test",
			"model":         "kling-4.5-preview",
			"upstreamModel": "kling-4.5-preview",
			"requestBody":   mpDecoded["requestBody"],
		})
		require.NoError(t, err)
		var mps map[string]any
		msb, _ := common.Marshal(mpSubmit)
		require.NoError(t, common.Unmarshal(msb, &mps))
		assert.Equal(t, false, mps["body"].(map[string]any)["audio"])

		_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "kling-4.5-preview",
			"body": map[string]any{
				"kind": "multipart",
				"fields": map[string][]string{
					"prompt": {"bad flag"},
					"audio":  {"maybe"},
				},
			},
		})
		require.ErrorContains(t, err, "audio must be a boolean")
	})
}

func TestWave2PluginsStrictCodesBooleansDurationsAndRefVideo(t *testing.T) {
	load := func(key string) *jsplugin.LoadedPlugin {
		t.Helper()
		src, err := Source(key)
		require.NoError(t, err)
		p, err := jsplugin.NewRegistry().RegisterFactory(src, jsplugin.Options{Key: key})
		require.NoError(t, err)
		return p
	}

	for _, key := range []string{"linkmodel", "visionular"} {
		t.Run(key+"_strict_code_and_n", func(t *testing.T) {
			p := load(key)
			for _, badCode := range []any{nil, "", false, []any{0}} {
				_, err := p.Engine.Call(t.Context(), "parseSubmitResponse", map[string]any{}, map[string]any{
					"body": map[string]any{"code": badCode, "data": map[string]any{"task_id": "t_1"}},
				})
				require.Error(t, err, "code=%#v must be rejected", badCode)
			}
			_, err := p.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
				"model": "m", "apiKey": "k", "baseUrl": "https://api.example",
				"requestBody": map[string]any{"model": "m", "prompt": "cat", "n": true},
			})
			require.ErrorContains(t, err, "n must be an integer")
		})
	}

	t.Run("shanhai_wan_ref_video_zero_output_keeps_reservation", func(t *testing.T) {
		p := load("shanhai-wan")
		facts, err := p.Engine.Call(t.Context(), "extractUsageOnComplete",
			map[string]any{"state": map[string]any{"hasReferenceVideo": true}},
			map[string]any{},
			map[string]any{"usage": map[string]any{"input_video_duration": 5, "output_video_duration": 0}},
		)
		require.NoError(t, err)
		m, _ := facts.(map[string]any)
		assert.Empty(t, m)
	})

	t.Run("qihu360_media_rejects_fractional_duration_and_bool_n", func(t *testing.T) {
		p := load("qihu360-media")
		_, err := p.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
			"model": "wan3.0-video", "apiKey": "k", "baseUrl": "https://api.example",
			"requestBody": map[string]any{"model": "wan3.0-video", "prompt": "cat", "duration": 2.5},
		})
		require.ErrorContains(t, err, "must be an integer")
		_, err = p.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
			"model": "gpt-image-2", "apiKey": "k", "baseUrl": "https://api.example",
			"requestBody": map[string]any{"model": "gpt-image-2", "prompt": "cat", "n": true},
		})
		require.ErrorContains(t, err, "n must be an integer")
	})

	t.Run("doubao_5_0_validates_layer_decomposition_max_images", func(t *testing.T) {
		p := load("doubao")
		_, err := p.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
			"model": "doubao-seedream-5-0-pro-260628", "upstreamModel": "doubao-seedream-5-0-pro-260628",
			"action": "image_generation", "apiKey": "k", "baseUrl": "https://ark.example",
			"requestBody": map[string]any{
				"model":                       "doubao-seedream-5-0-pro-260628",
				"prompt":                      "split layers",
				"image":                       "https://example.com/in.png",
				"layer_decomposition":         true,
				"layer_decomposition_options": map[string]any{"max_images": 999},
			},
		})
		require.ErrorContains(t, err, "layer_decomposition_options.max_images")
	})
}
