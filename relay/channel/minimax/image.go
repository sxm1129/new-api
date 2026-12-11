package minimax

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

const maxMiniMaxH3ReferenceImages = 16

type MiniMaxH3ImageRequest struct {
	Model            string          `json:"model"`
	Prompt           string          `json:"prompt"`
	N                *uint           `json:"n,omitempty"`
	Size             string          `json:"size,omitempty"`
	Quality          string          `json:"quality,omitempty"`
	ResponseFormat   string          `json:"response_format,omitempty"`
	OutputFormat     json.RawMessage `json:"output_format,omitempty"`
	Background       json.RawMessage `json:"background,omitempty"`
	Style            json.RawMessage `json:"style,omitempty"`
	User             json.RawMessage `json:"user,omitempty"`
	AspectRatio      *string         `json:"aspect_ratio,omitempty"`
	PromptOptimizer  *bool           `json:"prompt_optimizer,omitempty"`
	AigcWatermark    *bool           `json:"aigc_watermark,omitempty"`
	Seed             *int64          `json:"seed,omitempty"`
	SubjectReference json.RawMessage `json:"subject_reference,omitempty"`
	Image            json.RawMessage `json:"image,omitempty"`
	Images           json.RawMessage `json:"images,omitempty"`
	Mask             json.RawMessage `json:"mask,omitempty"`
	Area             json.RawMessage `json:"area,omitempty"`
}

type MiniMaxImageRequest struct {
	Model           string `json:"model"`
	Prompt          string `json:"prompt"`
	AspectRatio     string `json:"aspect_ratio,omitempty"`
	ResponseFormat  string `json:"response_format,omitempty"`
	N               int    `json:"n,omitempty"`
	PromptOptimizer *bool  `json:"prompt_optimizer,omitempty"`
	AigcWatermark   *bool  `json:"aigc_watermark,omitempty"`
}

type MiniMaxImageResponse struct {
	ID   string `json:"id"`
	Data struct {
		ImageURLs   []string `json:"image_urls"`
		ImageBase64 []string `json:"image_base64"`
	} `json:"data"`
	Metadata map[string]any `json:"metadata"`
	BaseResp struct {
		StatusCode int    `json:"status_code"`
		StatusMsg  string `json:"status_msg"`
	} `json:"base_resp"`
}

func oaiImage2MiniMaxImageRequest(request dto.ImageRequest) MiniMaxImageRequest {
	responseFormat := normalizeMiniMaxResponseFormat(request.ResponseFormat)
	minimaxRequest := MiniMaxImageRequest{
		Model:          request.Model,
		Prompt:         request.Prompt,
		ResponseFormat: responseFormat,
		N:              1,
		AigcWatermark:  request.Watermark,
	}

	if request.Model == "" {
		minimaxRequest.Model = "image-01"
	}
	if request.N != nil && *request.N > 0 {
		minimaxRequest.N = int(*request.N)
	}
	if aspectRatio := aspectRatioFromImageRequest(request); aspectRatio != "" {
		minimaxRequest.AspectRatio = aspectRatio
	}
	if raw, ok := request.Extra["prompt_optimizer"]; ok {
		var promptOptimizer bool
		if err := common.Unmarshal(raw, &promptOptimizer); err == nil {
			minimaxRequest.PromptOptimizer = &promptOptimizer
		}
	}

	return minimaxRequest
}

func aspectRatioFromImageRequest(request dto.ImageRequest) string {
	if raw, ok := request.Extra["aspect_ratio"]; ok {
		var aspectRatio string
		if err := common.Unmarshal(raw, &aspectRatio); err == nil && aspectRatio != "" {
			return aspectRatio
		}
	}

	switch request.Size {
	case "1024x1024":
		return "1:1"
	case "1792x1024":
		return "16:9"
	case "1024x1792":
		return "9:16"
	case "1536x1024", "1248x832":
		return "3:2"
	case "1024x1536", "832x1248":
		return "2:3"
	case "1152x864":
		return "4:3"
	case "864x1152":
		return "3:4"
	case "1344x576":
		return "21:9"
	}

	width, height, ok := parseImageSize(request.Size)
	if !ok {
		return ""
	}
	ratio := reduceAspectRatio(width, height)
	switch ratio {
	case "1:1", "16:9", "4:3", "3:2", "2:3", "3:4", "9:16", "21:9":
		return ratio
	default:
		return ""
	}
}

func parseImageSize(size string) (int, int, bool) {
	parts := strings.Split(size, "x")
	if len(parts) != 2 {
		return 0, 0, false
	}
	width, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, false
	}
	height, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, false
	}
	if width <= 0 || height <= 0 {
		return 0, 0, false
	}
	return width, height, true
}

func reduceAspectRatio(width, height int) string {
	divisor := gcd(width, height)
	return fmt.Sprintf("%d:%d", width/divisor, height/divisor)
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	if a == 0 {
		return 1
	}
	return a
}

func normalizeMiniMaxResponseFormat(responseFormat string) string {
	switch strings.ToLower(responseFormat) {
	case "", "url":
		return "url"
	case "b64_json", "base64":
		return "base64"
	default:
		return responseFormat
	}
}

func responseMiniMax2OpenAIImage(response *MiniMaxImageResponse, info *relaycommon.RelayInfo) (*dto.ImageResponse, int, error) {
	imageResponse := &dto.ImageResponse{
		Created: info.StartTime.Unix(),
	}

	validURLs := 0
	for _, imageURL := range response.Data.ImageURLs {
		if strings.TrimSpace(imageURL) != "" {
			imageResponse.Data = append(imageResponse.Data, dto.ImageData{Url: imageURL})
			validURLs++
		}
	}
	validB64s := 0
	for _, imageBase64 := range response.Data.ImageBase64 {
		if strings.TrimSpace(imageBase64) != "" {
			imageResponse.Data = append(imageResponse.Data, dto.ImageData{B64Json: imageBase64})
			validB64s++
		}
	}
	if len(response.Metadata) > 0 {
		metadata, err := common.Marshal(response.Metadata)
		if err != nil {
			return nil, 0, err
		}
		imageResponse.Metadata = metadata
	}

	return imageResponse, max(validURLs, validB64s), nil
}

func miniMaxImageHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	service.CloseResponseBodyGracefully(resp)

	var minimaxResponse MiniMaxImageResponse
	if err := common.Unmarshal(responseBody, &minimaxResponse); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if minimaxResponse.BaseResp.StatusCode != 0 {
		statusCode := resp.StatusCode
		if statusCode < http.StatusBadRequest {
			statusCode = http.StatusBadGateway
		}
		return nil, types.WithOpenAIError(types.OpenAIError{
			Message: minimaxResponse.BaseResp.StatusMsg,
			Type:    "minimax_image_error",
			Code:    fmt.Sprintf("%d", minimaxResponse.BaseResp.StatusCode),
		}, statusCode)
	}

	openAIResponse, imageCount, err := responseMiniMax2OpenAIImage(&minimaxResponse, info)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if imageCount == 0 {
		return nil, types.WithOpenAIError(types.OpenAIError{
			Message: "no valid images returned from minimax upstream",
			Type:    "minimax_image_error",
			Code:    "empty_image_response",
		}, http.StatusBadGateway)
	}
	info.UpdateImageCount(int64(imageCount))
	jsonResponse, err := common.Marshal(openAIResponse)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}

	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	if _, err := c.Writer.Write(jsonResponse); err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}

	return &dto.Usage{}, nil
}

func convertMiniMaxH3ImageRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.ImageRequest, modelName string) (any, string, error) {
	if request.N != nil && *request.N > dto.MaxImageN {
		return nil, "", types.NewErrorWithStatusCode(
			fmt.Errorf("n must be an integer between 1 and %d", dto.MaxImageN),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	isJSON := c == nil || c.Request == nil || strings.Contains(strings.ToLower(c.GetHeader("Content-Type")), "application/json")
	if info.RelayMode == constant.RelayModeImagesEdits && !isJSON {
		return convertMiniMaxH3ImageEditMultipart(c, request, modelName)
	}

	h3Req := MiniMaxH3ImageRequest{
		Model:          modelName,
		Prompt:         request.Prompt,
		Size:           request.Size,
		Quality:        request.Quality,
		ResponseFormat: request.ResponseFormat,
		OutputFormat:   nonNullRawMessage(request.OutputFormat),
		Background:     nonNullRawMessage(request.Background),
		Style:          nonNullRawMessage(request.Style),
		User:           nonNullRawMessage(request.User),
		AigcWatermark:  request.Watermark,
		Image:          nonNullRawMessage(request.Image),
		Images:         nonNullRawMessage(request.Images),
		Mask:           nonNullRawMessage(request.Mask),
	}
	if request.N != nil && *request.N > 0 {
		n := *request.N
		h3Req.N = &n
	}

	if raw, ok := request.Extra["aspect_ratio"]; ok && len(nonNullRawMessage(raw)) > 0 {
		var aspectRatio string
		if err := common.Unmarshal(raw, &aspectRatio); err != nil {
			return nil, "", types.NewErrorWithStatusCode(
				fmt.Errorf("invalid aspect_ratio: %w", err),
				types.ErrorCodeInvalidRequest,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
		}
		h3Req.AspectRatio = &aspectRatio
	}
	if raw, ok := request.Extra["prompt_optimizer"]; ok && len(nonNullRawMessage(raw)) > 0 {
		var promptOptimizer bool
		if err := common.Unmarshal(raw, &promptOptimizer); err != nil {
			return nil, "", types.NewErrorWithStatusCode(
				fmt.Errorf("invalid prompt_optimizer: %w", err),
				types.ErrorCodeInvalidRequest,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
		}
		h3Req.PromptOptimizer = &promptOptimizer
	}
	if raw, ok := request.Extra["aigc_watermark"]; ok && len(nonNullRawMessage(raw)) > 0 {
		var watermark bool
		if err := common.Unmarshal(raw, &watermark); err != nil {
			return nil, "", types.NewErrorWithStatusCode(
				fmt.Errorf("invalid aigc_watermark: %w", err),
				types.ErrorCodeInvalidRequest,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
		}
		h3Req.AigcWatermark = &watermark
	}
	if raw, ok := request.Extra["seed"]; ok && len(nonNullRawMessage(raw)) > 0 {
		var seed int64
		if err := common.Unmarshal(raw, &seed); err != nil {
			return nil, "", types.NewErrorWithStatusCode(
				fmt.Errorf("invalid seed: %w", err),
				types.ErrorCodeInvalidRequest,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
		}
		h3Req.Seed = &seed
	}
	if raw, ok := request.Extra["subject_reference"]; ok {
		h3Req.SubjectReference = nonNullRawMessage(raw)
	}
	if len(h3Req.Image) == 0 {
		if raw, ok := request.Extra["image"]; ok {
			h3Req.Image = nonNullRawMessage(raw)
		}
	}
	if len(h3Req.Images) == 0 {
		if raw, ok := request.Extra["images"]; ok {
			h3Req.Images = nonNullRawMessage(raw)
		}
	}
	if len(h3Req.Mask) == 0 {
		if raw, ok := request.Extra["mask"]; ok {
			h3Req.Mask = nonNullRawMessage(raw)
		}
	}
	if raw, ok := request.Extra["area"]; ok {
		h3Req.Area = nonNullRawMessage(raw)
	}

	refCount := countJSONReferenceImages(h3Req.Image) +
		countJSONReferenceImages(h3Req.Images) +
		countJSONReferenceImages(h3Req.SubjectReference)
	if info.RelayMode == constant.RelayModeImagesEdits && refCount == 0 {
		return nil, "", types.NewErrorWithStatusCode(
			errors.New("image is required"),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if refCount > maxMiniMaxH3ReferenceImages {
		return nil, "", types.NewErrorWithStatusCode(
			fmt.Errorf("reference image count %d exceeds maximum %d", refCount, maxMiniMaxH3ReferenceImages),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	return h3Req, "", nil
}

var multipartDispositionSanitizer = strings.NewReplacer("\r", "", "\n", "")

func convertMiniMaxH3ImageEditMultipart(c *gin.Context, request dto.ImageRequest, modelName string) (*bytes.Buffer, string, error) {
	mf := c.Request.MultipartForm
	if mf == nil {
		form, err := common.ParseMultipartFormReusable(c)
		if err != nil {
			return nil, "", types.NewErrorWithStatusCode(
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
	if mf == nil {
		return nil, "", types.NewErrorWithStatusCode(
			errors.New("no multipart form data found"),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	for _, streamVal := range mf.Value["stream"] {
		if parsed, err := strconv.ParseBool(strings.TrimSpace(streamVal)); err == nil && parsed {
			return nil, "", types.NewErrorWithStatusCode(
				errors.New("streaming is not supported for MiniMax image generation"),
				types.ErrorCodeInvalidRequest,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
		}
	}
	if nValues := mf.Value["n"]; len(nValues) > 1 {
		return nil, "", types.NewErrorWithStatusCode(
			errors.New(`duplicate multipart form field "n"`),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	} else if len(nValues) == 1 && strings.TrimSpace(nValues[0]) != "" {
		parsedN, err := strconv.ParseUint(strings.TrimSpace(nValues[0]), 10, 64)
		if err != nil || parsedN == 0 || parsedN > dto.MaxImageN {
			return nil, "", types.NewErrorWithStatusCode(
				fmt.Errorf("n must be an integer between 1 and %d", dto.MaxImageN),
				types.ErrorCodeInvalidRequest,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
		}
	}

	refCount := 0
	for fieldName, files := range mf.File {
		if isImageFieldName(fieldName) {
			refCount += len(files)
		}
	}
	for fieldName, values := range mf.Value {
		if isImageFieldName(fieldName) {
			for _, v := range values {
				if strings.TrimSpace(v) != "" {
					refCount++
				}
			}
		}
	}
	if refCount == 0 {
		return nil, "", types.NewErrorWithStatusCode(
			errors.New("image is required"),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if refCount > maxMiniMaxH3ReferenceImages {
		return nil, "", types.NewErrorWithStatusCode(
			fmt.Errorf("reference image count %d exceeds maximum %d", refCount, maxMiniMaxH3ReferenceImages),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	var requestBody bytes.Buffer
	writer := multipart.NewWriter(&requestBody)
	if err := writer.WriteField("model", cmp.Or(modelName, request.Model)); err != nil {
		return nil, "", err
	}
	for key, values := range mf.Value {
		if key == "model" {
			continue
		}
		for _, value := range values {
			if err := writer.WriteField(key, value); err != nil {
				return nil, "", err
			}
		}
	}
	for fieldName, files := range mf.File {
		for i, fileHeader := range files {
			file, err := fileHeader.Open()
			if err != nil {
				return nil, "", fmt.Errorf("failed to open multipart file %s[%d]: %w", fieldName, i, err)
			}
			mimeType := strings.TrimSpace(fileHeader.Header.Get("Content-Type"))
			if mimeType == "" || mimeType == "application/octet-stream" {
				switch strings.ToLower(filepath.Ext(fileHeader.Filename)) {
				case ".jpg", ".jpeg":
					mimeType = "image/jpeg"
				case ".png":
					mimeType = "image/png"
				case ".webp":
					mimeType = "image/webp"
				case ".gif":
					mimeType = "image/gif"
				default:
					mimeType = "application/octet-stream"
				}
			}
			h := make(textproto.MIMEHeader)
			h.Set("Content-Disposition", multipart.FileContentDisposition(
				multipartDispositionSanitizer.Replace(fieldName),
				multipartDispositionSanitizer.Replace(fileHeader.Filename),
			))
			h.Set("Content-Type", mimeType)
			part, err := writer.CreatePart(h)
			if err != nil {
				_ = file.Close()
				return nil, "", fmt.Errorf("failed to create multipart part %s[%d]: %w", fieldName, i, err)
			}
			if _, err := io.Copy(part, file); err != nil {
				_ = file.Close()
				return nil, "", fmt.Errorf("failed to copy multipart file %s[%d]: %w", fieldName, i, err)
			}
			_ = file.Close()
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return &requestBody, writer.FormDataContentType(), nil
}

func isImageFieldName(fieldName string) bool {
	return fieldName == "image" || fieldName == "image[]" || strings.HasPrefix(fieldName, "image[") ||
		fieldName == "images" || fieldName == "images[]" || strings.HasPrefix(fieldName, "images[")
}

func nonNullRawMessage(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	return trimmed
}

func countJSONReferenceImages(raw json.RawMessage) int {
	trimmed := nonNullRawMessage(raw)
	if len(trimmed) == 0 {
		return 0
	}
	parsed := ojson.ParseBytes(trimmed)
	switch {
	case parsed.IsArray():
		return len(parsed.Array())
	case parsed.Type == ojson.String:
		if strings.TrimSpace(parsed.String()) != "" {
			return 1
		}
		return 0
	case parsed.IsObject():
		return 1
	default:
		return 0
	}
}

func miniMaxH3ImageHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}

	var envelope struct {
		dto.SimpleResponse
		BaseResp struct {
			StatusCode int    `json:"status_code"`
			StatusMsg  string `json:"status_msg"`
		} `json:"base_resp"`
	}
	if err := common.Unmarshal(responseBody, &envelope); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if envelope.BaseResp.StatusCode != 0 {
		statusCode := resp.StatusCode
		if statusCode < http.StatusBadRequest {
			statusCode = http.StatusBadGateway
		}
		return nil, types.WithOpenAIError(types.OpenAIError{
			Message: cmp.Or(envelope.BaseResp.StatusMsg, fmt.Sprintf("minimax image error: %d", envelope.BaseResp.StatusCode)),
			Type:    "minimax_image_error",
			Code:    fmt.Sprintf("%d", envelope.BaseResp.StatusCode),
		}, statusCode)
	}
	if oaiError := envelope.GetOpenAIError(); oaiError != nil && (oaiError.Type != "" || oaiError.Message != "") {
		statusCode := resp.StatusCode
		if statusCode < http.StatusBadRequest {
			statusCode = http.StatusBadGateway
		}
		return nil, types.WithOpenAIError(*oaiError, statusCode)
	}

	imageCount := openai.OpenAIImageResponseCount(responseBody)
	if imageCount <= 0 {
		return nil, types.WithOpenAIError(types.OpenAIError{
			Message: "no valid images returned from minimax upstream",
			Type:    "minimax_image_error",
			Code:    "empty_image_response",
		}, http.StatusBadGateway)
	}
	info.UpdateImageCount(imageCount)

	service.IOCopyBytesGracefully(c, resp, responseBody)

	usage := envelope.Usage
	if usage.PromptTokens == 0 && usage.InputTokens > 0 {
		usage.PromptTokens = usage.InputTokens
	}
	if usage.CompletionTokens == 0 && usage.OutputTokens > 0 {
		usage.CompletionTokens = usage.OutputTokens
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	return &usage, nil
}
