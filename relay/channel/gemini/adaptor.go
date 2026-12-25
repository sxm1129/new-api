package gemini

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

const maxGeminiReferenceImages = 16

type Adaptor struct {
}

func (a *Adaptor) ConvertGeminiRequest(c *gin.Context, info *relaycommon.RelayInfo, request *dto.GeminiChatRequest) (any, error) {
	if err := relayconvert.ApplyGeminiThinkingConfigChecked(request, info); err != nil {
		return nil, err
	}
	if len(request.Contents) > 0 {
		for i, content := range request.Contents {
			if i == 0 {
				if request.Contents[0].Role == "" {
					request.Contents[0].Role = "user"
				}
			}
			for _, part := range content.Parts {
				if part.FileData != nil {
					if part.FileData.MimeType == "" && strings.Contains(part.FileData.FileUri, "www.youtube.com") {
						part.FileData.MimeType = "video/webm"
					}
				}
			}
		}
	}
	return request, nil
}

func (a *Adaptor) ConvertClaudeRequest(c *gin.Context, info *relaycommon.RelayInfo, req *dto.ClaudeRequest) (any, error) {
	result, err := service.ConvertRequest(c, info, types.RelayFormatGemini, req)
	if err != nil {
		return nil, err
	}
	geminiRequest, ok := result.Value.(*dto.GeminiChatRequest)
	if !ok {
		return nil, fmt.Errorf("expected Gemini generateContent request, got %T", result.Value)
	}
	return geminiRequest, nil
}

func (a *Adaptor) ConvertAudioRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.AudioRequest) (io.Reader, error) {
	//TODO implement me
	return nil, errors.New("not implemented")
}

func (a *Adaptor) ConvertImageRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.ImageRequest) (any, error) {
	if (request.Stream != nil && *request.Stream) || (info != nil && info.IsStream) {
		return nil, types.NewErrorWithStatusCode(
			errors.New("streaming is not supported for Gemini image generation"),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if request.N != nil && *request.N > dto.MaxImageN {
		return nil, types.NewErrorWithStatusCode(
			fmt.Errorf("n must be an integer between 1 and %d", dto.MaxImageN),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	upstreamModel := ""
	if info != nil {
		upstreamModel = cmp.Or(info.GetUpstreamModelName(), info.OriginModelName)
	}
	if !strings.HasPrefix(strings.ToLower(upstreamModel), "imagen") {
		return convertGeminiNativeImageRequest(c, info, request)
	}
	if info != nil && info.RelayMode == constant.RelayModeImagesEdits {
		return nil, types.NewErrorWithStatusCode(
			fmt.Errorf("model %s does not support image edits", upstreamModel),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	// convert size to aspect ratio but allow user to specify aspect ratio
	aspectRatio := "1:1" // default aspect ratio
	size := strings.TrimSpace(request.Size)
	if size != "" {
		if strings.Contains(size, ":") {
			aspectRatio = size
		} else {
			switch size {
			case "256x256", "512x512", "1024x1024":
				aspectRatio = "1:1"
			case "1536x1024":
				aspectRatio = "3:2"
			case "1024x1536":
				aspectRatio = "2:3"
			case "1024x1792":
				aspectRatio = "9:16"
			case "1792x1024":
				aspectRatio = "16:9"
			}
		}
	}

	// build gemini imagen request
	geminiRequest := dto.GeminiImageRequest{
		Instances: []dto.GeminiImageInstance{
			{
				Prompt: request.Prompt,
			},
		},
		Parameters: dto.GeminiImageParameters{
			SampleCount:      int(lo.FromPtrOr(request.N, uint(1))),
			AspectRatio:      aspectRatio,
			PersonGeneration: "allow_adult", // default allow adult
		},
	}

	// Set imageSize when quality parameter is specified
	// Map quality parameter to imageSize (only supported by Standard and Ultra models)
	// quality values: auto, high, medium, low (for gpt-image-1), hd, standard (for dall-e-3)
	// imageSize values: 1K (default), 2K
	// https://ai.google.dev/gemini-api/docs/imagen
	// https://platform.openai.com/docs/api-reference/images/create
	if request.Quality != "" {
		imageSize := "1K" // default
		switch request.Quality {
		case "hd", "high":
			imageSize = "2K"
		case "2K":
			imageSize = "2K"
		case "standard", "medium", "low", "auto", "1K":
			imageSize = "1K"
		default:
			// unknown quality value, default to 1K
			imageSize = "1K"
		}
		geminiRequest.Parameters.ImageSize = imageSize
	}

	return geminiRequest, nil
}

func convertGeminiNativeImageRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.ImageRequest) (any, error) {
	prompt := request.Prompt
	size := strings.TrimSpace(request.Size)
	quality := strings.TrimSpace(request.Quality)
	extraAspectRatio := ""
	extraImageSize := ""
	var n uint
	if request.N != nil && *request.N > 0 {
		n = *request.N
	}

	if raw, ok := request.Extra["aspect_ratio"]; ok {
		var ar string
		if err := common.Unmarshal(raw, &ar); err == nil {
			extraAspectRatio = strings.TrimSpace(ar)
		}
	}
	if raw, ok := request.Extra["image_size"]; ok {
		var is string
		if err := common.Unmarshal(raw, &is); err == nil {
			extraImageSize = strings.TrimSpace(is)
		}
	} else if raw, ok := request.Extra["resolution"]; ok {
		var is string
		if err := common.Unmarshal(raw, &is); err == nil {
			extraImageSize = strings.TrimSpace(is)
		}
	}

	reqCtx := context.Background()
	if c != nil && c.Request != nil {
		reqCtx = c.Request.Context()
	}

	var imageParts []dto.GeminiPart
	isMultipart := c != nil && c.Request != nil &&
		strings.Contains(strings.ToLower(c.GetHeader("Content-Type")), "multipart/form-data")
	if isMultipart {
		mf := c.Request.MultipartForm
		if mf == nil {
			form, err := common.ParseMultipartFormReusable(c)
			if err != nil {
				return nil, types.NewErrorWithStatusCode(
					fmt.Errorf("failed to parse multipart form: %w", err),
					types.ErrorCodeInvalidRequest,
					http.StatusBadRequest,
					types.ErrOptionWithSkipRetry(),
				)
			}
			c.Request.MultipartForm = form
			c.Request.PostForm = url.Values(form.Value)
			mf = form
		}
		if mf != nil {
			if nValues := mf.Value["n"]; len(nValues) > 1 {
				return nil, types.NewErrorWithStatusCode(
					errors.New(`duplicate multipart form field "n"`),
					types.ErrorCodeInvalidRequest,
					http.StatusBadRequest,
					types.ErrOptionWithSkipRetry(),
				)
			} else if len(nValues) == 1 && strings.TrimSpace(nValues[0]) != "" {
				parsedN, err := strconv.ParseUint(strings.TrimSpace(nValues[0]), 10, 64)
				if err != nil || parsedN == 0 || parsedN > dto.MaxImageN {
					return nil, types.NewErrorWithStatusCode(
						fmt.Errorf("n must be an integer between 1 and %d", dto.MaxImageN),
						types.ErrorCodeInvalidRequest,
						http.StatusBadRequest,
						types.ErrOptionWithSkipRetry(),
					)
				}
				n = uint(parsedN)
			}
			if prompt == "" && len(mf.Value["prompt"]) > 0 {
				prompt = mf.Value["prompt"][0]
			}
			if size == "" && len(mf.Value["size"]) > 0 {
				size = strings.TrimSpace(mf.Value["size"][0])
			}
			if quality == "" && len(mf.Value["quality"]) > 0 {
				quality = strings.TrimSpace(mf.Value["quality"][0])
			}
			if extraAspectRatio == "" && len(mf.Value["aspect_ratio"]) > 0 {
				extraAspectRatio = strings.TrimSpace(mf.Value["aspect_ratio"][0])
			}
			if extraImageSize == "" && len(mf.Value["image_size"]) > 0 {
				extraImageSize = strings.TrimSpace(mf.Value["image_size"][0])
			}
			if extraImageSize == "" && len(mf.Value["resolution"]) > 0 {
				extraImageSize = strings.TrimSpace(mf.Value["resolution"][0])
			}
			fileKeys := make([]string, 0, len(mf.File))
			for fieldName := range mf.File {
				if isGeminiImageFieldName(fieldName) && fieldName != "mask" {
					fileKeys = append(fileKeys, fieldName)
				}
			}
			slices.SortFunc(fileKeys, compareGeminiImageFieldNames)

			valueKeys := make([]string, 0, len(mf.Value))
			for fieldName := range mf.Value {
				if isGeminiImageFieldName(fieldName) && fieldName != "mask" {
					valueKeys = append(valueKeys, fieldName)
				}
			}
			slices.SortFunc(valueKeys, compareGeminiImageFieldNames)

			var primaryFiles []*multipart.FileHeader
			for _, fieldName := range fileKeys {
				primaryFiles = append(primaryFiles, mf.File[fieldName]...)
			}
			var primaryValues []string
			for _, fieldName := range valueKeys {
				for _, rawVal := range mf.Value[fieldName] {
					if trimmed := strings.TrimSpace(rawVal); trimmed != "" {
						primaryValues = append(primaryValues, trimmed)
					}
				}
			}
			maskFiles := mf.File["mask"]
			var maskValues []string
			for _, rawVal := range mf.Value["mask"] {
				if trimmed := strings.TrimSpace(rawVal); trimmed != "" {
					maskValues = append(maskValues, trimmed)
				}
			}
			refCount := len(primaryFiles) + len(primaryValues) + len(maskFiles) + len(maskValues)
			if refCount > maxGeminiReferenceImages {
				return nil, types.NewErrorWithStatusCode(
					fmt.Errorf("reference image count %d exceeds maximum %d", refCount, maxGeminiReferenceImages),
					types.ErrorCodeInvalidRequest,
					http.StatusBadRequest,
					types.ErrOptionWithSkipRetry(),
				)
			}
			for _, fileHeader := range primaryFiles {
				part, err := multipartFileToGeminiInlinePart(fileHeader)
				if err != nil {
					return nil, types.NewErrorWithStatusCode(
						err,
						types.ErrorCodeInvalidRequest,
						http.StatusBadRequest,
						types.ErrOptionWithSkipRetry(),
					)
				}
				imageParts = append(imageParts, part)
			}
			for _, rawVal := range primaryValues {
				part, err := imageStringToGeminiInlinePart(reqCtx, rawVal)
				if err != nil {
					return nil, types.NewErrorWithStatusCode(
						err,
						types.ErrorCodeInvalidRequest,
						http.StatusBadRequest,
						types.ErrOptionWithSkipRetry(),
					)
				}
				imageParts = append(imageParts, part)
			}
			for _, fileHeader := range maskFiles {
				part, err := multipartFileToGeminiInlinePart(fileHeader)
				if err != nil {
					return nil, types.NewErrorWithStatusCode(
						err,
						types.ErrorCodeInvalidRequest,
						http.StatusBadRequest,
						types.ErrOptionWithSkipRetry(),
					)
				}
				imageParts = append(imageParts, part)
			}
			for _, rawVal := range maskValues {
				part, err := imageStringToGeminiInlinePart(reqCtx, rawVal)
				if err != nil {
					return nil, types.NewErrorWithStatusCode(
						err,
						types.ErrorCodeInvalidRequest,
						http.StatusBadRequest,
						types.ErrOptionWithSkipRetry(),
					)
				}
				imageParts = append(imageParts, part)
			}
		}
	}

	if !isMultipart {
		rawImageInputs := []json.RawMessage{
			request.Image,
			request.Images,
			request.Extra["image"],
			request.Extra["images"],
		}
		var jsonImageRefs []string
		for _, rawInput := range rawImageInputs {
			jsonImageRefs = append(jsonImageRefs, extractGeminiImageInputStrings(rawInput)...)
		}
		if len(jsonImageRefs) > maxGeminiReferenceImages {
			return nil, types.NewErrorWithStatusCode(
				fmt.Errorf("reference image count %d exceeds maximum %d", len(jsonImageRefs), maxGeminiReferenceImages),
				types.ErrorCodeInvalidRequest,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
		}
		for _, item := range jsonImageRefs {
			part, err := imageStringToGeminiInlinePart(reqCtx, item)
			if err != nil {
				return nil, types.NewErrorWithStatusCode(
					err,
					types.ErrorCodeInvalidRequest,
					http.StatusBadRequest,
					types.ErrOptionWithSkipRetry(),
				)
			}
			imageParts = append(imageParts, part)
		}
	}

	if info != nil && info.RelayMode == constant.RelayModeImagesEdits && len(imageParts) == 0 {
		return nil, types.NewErrorWithStatusCode(
			errors.New("image is required for image edits"),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	parts := make([]dto.GeminiPart, 0, 1+len(imageParts))
	if prompt != "" {
		parts = append(parts, dto.GeminiPart{Text: prompt})
	}
	parts = append(parts, imageParts...)
	if len(parts) == 0 {
		return nil, types.NewErrorWithStatusCode(
			errors.New("prompt or image is required"),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	aspectRatio, inferredSize := resolveGeminiImageDimensions(size, extraAspectRatio)
	imageSize := cmp.Or(normalizeGeminiImageSize(extraImageSize), normalizeGeminiImageSize(quality), inferredSize)

	genConfig := dto.GeminiChatGenerationConfig{
		ResponseModalities: []string{"TEXT", "IMAGE"},
	}
	if n > 0 {
		candidateCount := int(n)
		genConfig.CandidateCount = &candidateCount
	}
	imageConfig := make(map[string]any)
	if aspectRatio != "" {
		imageConfig["aspectRatio"] = aspectRatio
	}
	if imageSize != "" {
		imageConfig["imageSize"] = imageSize
	}
	if len(imageConfig) > 0 {
		encodedConfig, err := common.Marshal(imageConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal Gemini imageConfig: %w", err)
		}
		genConfig.ImageConfig = encodedConfig
	}

	return dto.GeminiChatRequest{
		Contents: []dto.GeminiChatContent{
			{
				Role:  "user",
				Parts: parts,
			},
		},
		GenerationConfig: genConfig,
	}, nil
}

func isGeminiImageFieldName(fieldName string) bool {
	return fieldName == "image" || fieldName == "image[]" || strings.HasPrefix(fieldName, "image[") ||
		fieldName == "images" || fieldName == "images[]" || strings.HasPrefix(fieldName, "images[") ||
		fieldName == "mask"
}

func compareGeminiImageFieldNames(a, b string) int {
	if a == b {
		return 0
	}
	if a == "mask" {
		return 1
	}
	if b == "mask" {
		return -1
	}
	prefixA, idxA, okA := parseIndexedFieldName(a)
	prefixB, idxB, okB := parseIndexedFieldName(b)
	if okA && okB && prefixA == prefixB {
		if c := cmp.Compare(idxA, idxB); c != 0 {
			return c
		}
	}
	return cmp.Compare(a, b)
}

func parseIndexedFieldName(fieldName string) (string, int, bool) {
	prefix, rest, ok := strings.Cut(fieldName, "[")
	if !ok {
		return "", 0, false
	}
	indexText, ok := strings.CutSuffix(rest, "]")
	if !ok || indexText == "" {
		return "", 0, false
	}
	idx, err := strconv.Atoi(indexText)
	if err != nil || idx < 0 {
		return "", 0, false
	}
	return prefix, idx, true
}

func extractGeminiImageInputStrings(raw json.RawMessage) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	parsed := ojson.ParseBytes(trimmed)
	var out []string
	appendItem := func(item ojson.Result) {
		switch {
		case item.Type == ojson.String:
			if v := strings.TrimSpace(item.String()); v != "" {
				out = append(out, v)
			}
		case item.IsObject():
			for _, key := range []string{"url", "image_url", "b64_json", "data"} {
				v := item.Get(key)
				if v.Type == ojson.String && strings.TrimSpace(v.String()) != "" {
					out = append(out, strings.TrimSpace(v.String()))
					break
				}
			}
		}
	}
	if parsed.IsArray() {
		parsed.ForEach(func(_, item ojson.Result) bool {
			appendItem(item)
			return true
		})
	} else {
		appendItem(parsed)
	}
	return out
}

func multipartFileToGeminiInlinePart(fileHeader *multipart.FileHeader) (dto.GeminiPart, error) {
	file, err := fileHeader.Open()
	if err != nil {
		return dto.GeminiPart{}, fmt.Errorf("failed to open image file %q: %w", fileHeader.Filename, err)
	}
	data, err := io.ReadAll(file)
	_ = file.Close()
	if err != nil {
		return dto.GeminiPart{}, fmt.Errorf("failed to read image file %q: %w", fileHeader.Filename, err)
	}
	if len(data) == 0 {
		return dto.GeminiPart{}, fmt.Errorf("image file %q is empty", fileHeader.Filename)
	}
	mimeType, _, _ := strings.Cut(fileHeader.Header.Get("Content-Type"), ";")
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	if !strings.HasPrefix(mimeType, "image/") {
		detected, _, _ := strings.Cut(http.DetectContentType(data), ";")
		detected = strings.ToLower(strings.TrimSpace(detected))
		if strings.HasPrefix(detected, "image/") {
			mimeType = detected
		} else {
			switch strings.ToLower(filepath.Ext(fileHeader.Filename)) {
			case ".jpg", ".jpeg":
				mimeType = "image/jpeg"
			case ".webp":
				mimeType = "image/webp"
			case ".gif":
				mimeType = "image/gif"
			default:
				mimeType = "image/png"
			}
		}
	}
	return dto.GeminiPart{
		InlineData: &dto.GeminiInlineData{
			MimeType: mimeType,
			Data:     base64.StdEncoding.EncodeToString(data),
		},
	}, nil
}

func imageStringToGeminiInlinePart(ctx context.Context, raw string) (dto.GeminiPart, error) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	var (
		mimeType string
		b64Data  string
		err      error
	)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		mimeType, b64Data, err = service.GetImageFromUrlWithContext(ctx, raw)
	} else {
		mimeType, b64Data, err = service.DecodeBase64FileData(raw)
	}
	if err != nil {
		return dto.GeminiPart{}, fmt.Errorf("invalid edit image input: %w", err)
	}
	mediaType, _, _ := strings.Cut(mimeType, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if !strings.HasPrefix(mediaType, "image/") {
		return dto.GeminiPart{}, fmt.Errorf("unsupported edit image mime type: %s", mimeType)
	}
	trimmedData := strings.TrimSpace(b64Data)
	if trimmedData == "" {
		return dto.GeminiPart{}, errors.New("empty edit image data")
	}
	return dto.GeminiPart{
		InlineData: &dto.GeminiInlineData{
			MimeType: mediaType,
			Data:     trimmedData,
		},
	}, nil
}

func isValidGeminiAspectRatio(ratio string) bool {
	switch ratio {
	case "1:1", "2:3", "3:2", "3:4", "4:3", "4:5", "5:4", "9:16", "16:9", "21:9":
		return true
	default:
		return false
	}
}

func resolveGeminiImageDimensions(size, extraAspectRatio string) (aspectRatio string, inferredImageSize string) {
	if isValidGeminiAspectRatio(extraAspectRatio) {
		aspectRatio = extraAspectRatio
	}
	if size == "" {
		return aspectRatio, ""
	}
	if normalizedSize := normalizeGeminiImageSize(size); normalizedSize != "" {
		return aspectRatio, normalizedSize
	}
	if aspectRatio == "" && isValidGeminiAspectRatio(size) {
		return size, ""
	}
	wStr, hStr, ok := strings.Cut(strings.ToLower(size), "x")
	if !ok {
		return aspectRatio, ""
	}
	w, errW := strconv.Atoi(strings.TrimSpace(wStr))
	h, errH := strconv.Atoi(strings.TrimSpace(hStr))
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return aspectRatio, ""
	}
	if max(w, h) >= 3072 {
		inferredImageSize = "4K"
	} else if max(w, h) >= 2048 {
		inferredImageSize = "2K"
	}
	if aspectRatio == "" {
		switch fmt.Sprintf("%dx%d", w, h) {
		case "1792x1024":
			aspectRatio = "16:9"
		case "1024x1792":
			aspectRatio = "9:16"
		default:
			a, b := w, h
			for b != 0 {
				a, b = b, a%b
			}
			reduced := fmt.Sprintf("%d:%d", w/a, h/a)
			if isValidGeminiAspectRatio(reduced) {
				aspectRatio = reduced
			}
		}
	}
	return aspectRatio, inferredImageSize
}

func normalizeGeminiImageSize(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "4k", "ultra":
		return "4K"
	case "2k", "hd", "high":
		return "2K"
	case "1k", "standard", "medium", "low":
		return "1K"
	default:
		return ""
	}
}

// imagenDefaultSampleCount is the number of images Imagen generates when a
// request names none, as Google's GenAI SDK documents it ("currently 4").
const imagenDefaultSampleCount = 4

// OutboundImageCount reads the image count of an image request body:
// Imagen generates parameters.sampleCount images (defaulting to 4 when
// instances is present); native Gemini generateContent uses
// generationConfig.candidateCount.
func (a *Adaptor) OutboundImageCount(body []byte) (*uint, error) {
	var request struct {
		Instances  any `json:"instances"`
		Parameters struct {
			SampleCount *uint `json:"sampleCount"`
		} `json:"parameters"`
		GenerationConfig struct {
			CandidateCount      *uint `json:"candidateCount"`
			CandidateCountSnake *uint `json:"candidate_count"`
		} `json:"generationConfig"`
		GenerationConfigSnake struct {
			CandidateCount      *uint `json:"candidateCount"`
			CandidateCountSnake *uint `json:"candidate_count"`
		} `json:"generation_config"`
	}
	if err := common.Unmarshal(body, &request); err != nil {
		return nil, err
	}
	if request.Instances != nil {
		if request.Parameters.SampleCount == nil {
			return common.GetPointer(uint(imagenDefaultSampleCount)), nil
		}
		return request.Parameters.SampleCount, nil
	}
	if request.Parameters.SampleCount != nil {
		return request.Parameters.SampleCount, nil
	}
	if request.GenerationConfig.CandidateCount != nil {
		return request.GenerationConfig.CandidateCount, nil
	}
	if request.GenerationConfig.CandidateCountSnake != nil {
		return request.GenerationConfig.CandidateCountSnake, nil
	}
	if request.GenerationConfigSnake.CandidateCount != nil {
		return request.GenerationConfigSnake.CandidateCount, nil
	}
	return request.GenerationConfigSnake.CandidateCountSnake, nil
}

func (a *Adaptor) Init(info *relaycommon.RelayInfo) {

}

// A model mapping can replace an embedding model name with an arbitrary ID.
// Route both the request and the reply by the validated operation.
func isEmbeddingRequest(info *relaycommon.RelayInfo) bool {
	return info.RelayMode == constant.RelayModeEmbeddings ||
		(info.RelayMode == constant.RelayModeGemini && (info.IsNativeGeminiEmbedding() || constant.IsGeminiEmbeddingPath(info.RequestURLPath)))
}

func (a *Adaptor) GetRequestURL(info *relaycommon.RelayInfo) (string, error) {
	version := cmp.Or(info.ApiVersion, model_setting.GetGeminiVersionSetting(info.UpstreamModelName), "v1beta")

	if isEmbeddingRequest(info) {
		action := "embedContent"
		if info.IsGeminiBatchEmbedding {
			action = "batchEmbedContents"
		}
		return fmt.Sprintf("%s/%s/models/%s:%s", info.ChannelBaseUrl, version, info.UpstreamModelName, action), nil
	}

	upstreamModel := strings.ToLower(info.UpstreamModelName)
	if strings.HasPrefix(upstreamModel, "imagen") {
		return fmt.Sprintf("%s/%s/models/%s:predict", info.ChannelBaseUrl, version, info.UpstreamModelName), nil
	}

	if info.RelayMode == constant.RelayModeImagesGenerations || info.RelayMode == constant.RelayModeImagesEdits {
		return fmt.Sprintf("%s/%s/models/%s:generateContent", info.ChannelBaseUrl, version, info.UpstreamModelName), nil
	}

	action := "generateContent"
	if info.IsStream {
		action = "streamGenerateContent?alt=sse"
		if info.RelayMode == constant.RelayModeGemini {
			info.DisablePing = true
		}
	}
	return fmt.Sprintf("%s/%s/models/%s:%s", info.ChannelBaseUrl, version, info.UpstreamModelName, action), nil
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Header, info *relaycommon.RelayInfo) error {
	if c != nil && c.Request != nil {
		channel.SetupApiRequestHeader(info, c, req)
	}
	if info.RelayMode == constant.RelayModeImagesGenerations || info.RelayMode == constant.RelayModeImagesEdits {
		req.Set("Content-Type", "application/json")
	}
	req.Set("x-goog-api-key", info.ApiKey)
	return nil
}

func (a *Adaptor) ConvertOpenAIRequest(c *gin.Context, info *relaycommon.RelayInfo, request *dto.GeneralOpenAIRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	result, err := service.ConvertRequest(c, info, types.RelayFormatGemini, request)
	if err != nil {
		return nil, err
	}
	return result.Value, nil
}

func (a *Adaptor) ConvertRerankRequest(c *gin.Context, relayMode int, request dto.RerankRequest) (any, error) {
	return nil, nil
}

func (a *Adaptor) ConvertEmbeddingRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.EmbeddingRequest) (any, error) {
	if request.Input == nil {
		return nil, errors.New("input is required")
	}
	// Gemini embeds text only. The request estimate billed for this channel
	// counts image, video and text parts, so a part must fail the request
	// instead of being dropped and charged without reaching Gemini.
	if items, ok := request.Input.([]any); ok && slices.ContainsFunc(items, func(item any) bool {
		_, isPart := item.(map[string]any)
		return isPart
	}) {
		return nil, types.NewErrorWithStatusCode(
			errors.New("gemini embedding models accept only plain text input; images, videos and other content parts are not supported"),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	inputs := request.ParseInput()
	if len(inputs) == 0 {
		return nil, errors.New("input is empty")
	}
	// We always build a batch-style payload with `requests`, so ensure we call the
	// batch endpoint upstream to avoid payload/endpoint mismatches.
	info.IsGeminiBatchEmbedding = true
	// process all inputs
	geminiRequests := make([]map[string]any, 0, len(inputs))
	for _, input := range inputs {
		geminiRequest := map[string]any{
			"model": fmt.Sprintf("models/%s", info.UpstreamModelName),
			"content": dto.GeminiChatContent{
				Parts: []dto.GeminiPart{
					{
						Text: input,
					},
				},
			},
		}

		// set specific parameters for different models
		// https://ai.google.dev/api/embeddings?hl=zh-cn#method:-models.embedcontent
		switch strings.ToLower(info.UpstreamModelName) {
		case "text-embedding-004", "gemini-embedding-exp-03-07", "gemini-embedding-001":
			// Only newer models introduced after 2024 support OutputDimensionality
			dimensions := lo.FromPtrOr(request.Dimensions, 0)
			if dimensions > 0 {
				geminiRequest["outputDimensionality"] = dimensions
			}
		}
		geminiRequests = append(geminiRequests, geminiRequest)
	}

	return map[string]any{
		"requests": geminiRequests,
	}, nil
}

func (a *Adaptor) ConvertOpenAIResponsesRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.OpenAIResponsesRequest) (any, error) {
	result, err := service.ConvertRequest(c, info, types.RelayFormatGemini, &request)
	if err != nil {
		return nil, err
	}
	geminiRequest, ok := result.Value.(*dto.GeminiChatRequest)
	if !ok {
		return nil, fmt.Errorf("expected Gemini generateContent request, got %T", result.Value)
	}
	return geminiRequest, nil
}

func (a *Adaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, requestBody io.Reader) (any, error) {
	return channel.DoApiRequest(a, c, info, requestBody)
}

func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (usage any, err *types.NewAPIError) {
	if info.RelayMode == constant.RelayModeImagesGenerations || info.RelayMode == constant.RelayModeImagesEdits {
		if strings.HasPrefix(strings.ToLower(info.UpstreamModelName), "imagen") {
			return GeminiImageHandler(c, info, resp)
		}
		return GeminiGenerateContentImageHandler(c, info, resp)
	}

	if info.RelayMode == constant.RelayModeResponses {
		if info.IsStream {
			return GeminiResponsesStreamHandler(c, info, resp)
		}
		return GeminiResponsesHandler(c, info, resp)
	}

	if isEmbeddingRequest(info) {
		if info.RelayMode == constant.RelayModeGemini {
			return NativeGeminiEmbeddingHandler(c, resp, info)
		}
		return GeminiEmbeddingHandler(c, info, resp)
	}

	if info.RelayMode == constant.RelayModeGemini {
		if info.IsStream {
			return GeminiTextGenerationStreamHandler(c, info, resp)
		} else {
			return GeminiTextGenerationHandler(c, info, resp)
		}
	}

	upstreamModel := strings.ToLower(info.UpstreamModelName)
	if strings.HasPrefix(upstreamModel, "imagen") {
		return GeminiImageHandler(c, info, resp)
	}

	if info.IsStream {
		return GeminiChatStreamHandler(c, info, resp)
	} else {
		return GeminiChatHandler(c, info, resp)
	}

}

func (a *Adaptor) GetModelList() []string {
	return ModelList
}

func (a *Adaptor) GetChannelName() string {
	return ChannelName
}
