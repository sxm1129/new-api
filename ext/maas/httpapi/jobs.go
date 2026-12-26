package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/ext/maas"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type jobHandler struct {
	db     *gorm.DB
	jobSvc *maas.JobService
}

func newJobHandler(db *gorm.DB) *jobHandler {
	return &jobHandler{
		db:     db,
		jobSvc: maas.NewJobService(db, nil),
	}
}

type jobParametersRequest struct {
	N               *int `json:"n,omitempty"`
	ImageCount      *int `json:"image_count,omitempty"`
	DurationSeconds *int `json:"duration_seconds,omitempty"`
	Seconds         *int `json:"seconds,omitempty"`
}

type createJobRequest struct {
	ModelID              string                `json:"model_id"`
	Model                string                `json:"model,omitempty"`
	Operation            string                `json:"operation"`
	Scenario             string                `json:"scenario,omitempty"`
	ImageCount           *int                  `json:"image_count,omitempty"`
	N                    *int                  `json:"n,omitempty"`
	Parameters           *jobParametersRequest `json:"parameters,omitempty"`
	DurationSeconds      *int                  `json:"duration_seconds,omitempty"`
	Seconds              *int                  `json:"seconds,omitempty"`
	Input                *string               `json:"input,omitempty"`
	InputCharacters      *int64                `json:"input_characters,omitempty"`
	AudioDurationSeconds *int64                `json:"audio_duration_seconds,omitempty"`
	AudioBytes           *int64                `json:"audio_bytes,omitempty"`
	Voice                string                `json:"voice,omitempty"`
	Format               string                `json:"format,omitempty"`
	ResponseFormat       string                `json:"response_format,omitempty"`
	InputAssetIDs        []string              `json:"input_asset_ids,omitempty"`
	IdempotencyKey       string                `json:"idempotency_key,omitempty"`
	ParentRequestID      string                `json:"parent_request_id,omitempty"`
}

const (
	maxJobJSONScanDepth = 512
	maxJobJSONKeyBytes  = 4096
)

var jobBillingDuplicateCheckKeys = map[string]struct{}{
	"model":                  {},
	"model_id":               {},
	"operation":              {},
	"scenario":               {},
	"image_count":            {},
	"n":                      {},
	"parameters":             {},
	"quality":                {},
	"size":                   {},
	"resolution":             {},
	"seconds":                {},
	"duration_seconds":       {},
	"input":                  {},
	"input_characters":       {},
	"audio_duration_seconds": {},
	"audio_bytes":            {},
	"voice":                  {},
	"format":                 {},
	"response_format":        {},
	"service_tier":           {},
	"input_asset_ids":        {},
	"speed":                  {},
	"background":             {},
	"output_format":          {},
	"moderation":             {},
	"input_fidelity":         {},
	"idempotency_key":        {},
	"parent_request_id":      {},
}

var jobParametersDuplicateCheckKeys = map[string]struct{}{
	"n":                {},
	"image_count":      {},
	"quality":          {},
	"size":             {},
	"resolution":       {},
	"seconds":          {},
	"duration_seconds": {},
}

type cancelJobRequest struct {
	Reason string `json:"reason,omitempty"`
}

func requireProjectScopedPrincipal(c *gin.Context) (*maas.MaaSPrincipal, bool) {
	setPrivateNoStore(c)
	principal := catalogPrincipalFromContext(c)
	if principal == nil || principal.OrganizationID <= 0 || principal.ProjectID <= 0 {
		writeErrorWithStatus(c, http.StatusUnauthorized, "unauthorized", "project-scoped credential required")
		return nil, false
	}
	return principal, true
}

// POST /maas/v1/jobs
func (h *jobHandler) createJob(c *gin.Context) {
	principal, ok := requireProjectScopedPrincipal(c)
	if !ok {
		return
	}

	if c.Request == nil || c.Request.Body == nil {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(c.Request.Body, maxJSONBodyBytes+1))
	if err != nil || len(rawBody) > maxJSONBodyBytes || len(bytes.TrimSpace(rawBody)) == 0 {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	if err := validateJobRequestJSONKeys(rawBody); err != nil {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	var req createJobRequest
	if err := common.Unmarshal(rawBody, &req); err != nil {
		writeError(c, maas.ErrInvalidInput)
		return
	}

	modelID := strings.TrimSpace(req.ModelID)
	if modelID == "" {
		modelID = strings.TrimSpace(req.Model)
	}
	operation := strings.TrimSpace(req.Operation)
	idempotencyKey := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if idempotencyKey == "" {
		idempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	}

	reqID := requestIDFromContext(c)
	headers := map[string]string{}
	if ct := strings.TrimSpace(c.GetHeader("Content-Type")); ct != "" {
		headers["Content-Type"] = ct
	}
	if idempotencyKey != "" {
		headers["Idempotency-Key"] = idempotencyKey
	}

	if operation == maas.OperationAudioSynthesize || operation == maas.OperationAudioTranscribe {
		if idempotencyKey == "" {
			writeError(c, maas.ErrInvalidInput)
			return
		}
		var inputCharacters int64
		if operation == maas.OperationAudioSynthesize {
			if req.Input == nil || strings.TrimSpace(*req.Input) == "" {
				writeError(c, maas.ErrInvalidInput)
				return
			}
			inputCharacters = int64(utf8.RuneCountInString(*req.Input))
			if inputCharacters < 1 || inputCharacters > maas.MaxTTSInputCharacters {
				writeError(c, maas.ErrInvalidInput)
				return
			}
		}
		format := strings.TrimSpace(req.Format)
		if format == "" {
			format = strings.TrimSpace(req.ResponseFormat)
		}

		admitted, err := h.jobSvc.AdmitAudioOperation(c.Request.Context(), maas.AdmitAudioInput{
			Principal:            *principal,
			ModelID:              modelID,
			Operation:            operation,
			Scenario:             strings.TrimSpace(req.Scenario),
			RequestID:            reqID,
			RootRequestID:        reqID,
			ParentRequestID:      strings.TrimSpace(req.ParentRequestID),
			PayloadHash:          maas.SHA256Hex(string(rawBody)),
			IdempotencyKey:       idempotencyKey,
			InputCharacters:      inputCharacters,
			AudioDurationSeconds: 0,
			AudioBytes:           0,
			Voice:                strings.TrimSpace(req.Voice),
			Format:               format,
			InputAssetIDs:        req.InputAssetIDs,
			Headers:              headers,
			Body:                 rawBody,
			Async:                true,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		var projectKeyID int64
		if principal.IsProjectKey() {
			projectKeyID = principal.ProjectKeyID
		}
		job, err := h.jobSvc.GetJob(c.Request.Context(), principal.OrganizationID, principal.ProjectID, projectKeyID, admitted.Operation.PublicID)
		if err != nil {
			writeError(c, err)
			return
		}
		job.Replayed = admitted.Replayed
		status := http.StatusCreated
		if job.Replayed {
			status = http.StatusOK
		}
		writeSuccess(c, status, job)
		return
	}

	var (
		paramsN               *int
		paramsImageCount      *int
		paramsDurationSeconds *int
		paramsSeconds         *int
	)
	if req.Parameters != nil {
		paramsN = req.Parameters.N
		paramsImageCount = req.Parameters.ImageCount
		paramsDurationSeconds = req.Parameters.DurationSeconds
		paramsSeconds = req.Parameters.Seconds
	}
	imageCount := 0
	if operation == maas.OperationImageGenerate || operation == maas.OperationImageEdit {
		resolvedCount := 0
		for _, candidate := range []*int{req.ImageCount, req.N, paramsN, paramsImageCount} {
			if candidate == nil {
				continue
			}
			if *candidate <= 0 || *candidate > maas.MaxImageCount {
				writeError(c, maas.ErrInvalidInput)
				return
			}
			if resolvedCount != 0 && resolvedCount != *candidate {
				writeError(c, maas.ErrInvalidInput)
				return
			}
			resolvedCount = *candidate
		}
		imageCount = resolvedCount
	} else {
		if (req.ImageCount != nil && *req.ImageCount < 0) ||
			(req.N != nil && *req.N < 0) ||
			(paramsN != nil && *paramsN < 0) ||
			(paramsImageCount != nil && *paramsImageCount < 0) {
			writeError(c, maas.ErrInvalidInput)
			return
		}
		if req.ImageCount != nil {
			imageCount = *req.ImageCount
		} else if req.N != nil && *req.N > 0 {
			imageCount = *req.N
		}
	}
	durationSeconds := 0
	hasDuration := false
	for _, candidate := range []*int{req.DurationSeconds, req.Seconds, paramsDurationSeconds, paramsSeconds} {
		if candidate == nil {
			continue
		}
		if *candidate < -1 || *candidate > maas.MaxVideoDurationSeconds {
			writeError(c, maas.ErrInvalidInput)
			return
		}
		if hasDuration && durationSeconds != *candidate {
			writeError(c, maas.ErrInvalidInput)
			return
		}
		durationSeconds = *candidate
		hasDuration = true
	}

	job, err := h.jobSvc.CreateJob(c.Request.Context(), maas.CreateJobInput{
		Principal:       *principal,
		ModelID:         modelID,
		Operation:       operation,
		Scenario:        strings.TrimSpace(req.Scenario),
		RequestID:       reqID,
		RootRequestID:   reqID,
		ParentRequestID: strings.TrimSpace(req.ParentRequestID),
		IdempotencyKey:  idempotencyKey,
		PayloadHash:     maas.SHA256Hex(string(rawBody)),
		ImageCount:      imageCount,
		DurationSeconds: durationSeconds,
		InputAssetIDs:   req.InputAssetIDs,
		Headers:         headers,
		Body:            rawBody,
	})
	if err != nil {
		writeError(c, err)
		return
	}
	status := http.StatusCreated
	if job != nil && job.Replayed {
		status = http.StatusOK
	}
	writeSuccess(c, status, job)
}

// GET /maas/v1/jobs
func (h *jobHandler) listJobs(c *gin.Context) {
	principal, ok := requireProjectScopedPrincipal(c)
	if !ok {
		return
	}
	pageReq, err := parsePageQuery(c)
	if err != nil {
		writeError(c, err)
		return
	}
	page, size, _ := maas.NormalizePage(pageReq)

	var projectKeyID int64
	if principal.IsProjectKey() {
		projectKeyID = principal.ProjectKeyID
	}

	res, err := h.jobSvc.ListJobs(c.Request.Context(), maas.ListJobsInput{
		OrganizationID: principal.OrganizationID,
		ProjectID:      principal.ProjectID,
		ProjectKeyID:   projectKeyID,
		OperationType:  strings.TrimSpace(c.Query("operation_type")),
		ExecutionState: strings.TrimSpace(c.Query("execution_state")),
		DeliveryState:  strings.TrimSpace(c.Query("delivery_state")),
		Page:           page,
		PageSize:       size,
	})
	if err != nil {
		writeError(c, err)
		return
	}
	writeSuccess(c, http.StatusOK, res)
}

func (h *jobHandler) requireJobInvokePrincipal(c *gin.Context) (*maas.MaaSPrincipal, bool) {
	principal, ok := requireProjectScopedPrincipal(c)
	if !ok {
		return nil, false
	}
	if !principal.IsProjectKey() && !principal.IsSession() {
		writeError(c, maas.ErrForbidden)
		return nil, false
	}
	if principal.IsSession() {
		if h.db == nil {
			writeError(c, maas.ErrMaaSUnavailable)
			return nil, false
		}
		ctxDB := h.db.WithContext(c.Request.Context())
		orgRole, err := maas.ResolveOrgRole(ctxDB, principal.OrganizationID, principal.ActorUserID)
		if err != nil {
			writeError(c, err)
			return nil, false
		}
		projectRole, err := maas.ResolveProjectRole(ctxDB, principal.OrganizationID, principal.ProjectID, principal.ActorUserID)
		if err != nil {
			writeError(c, err)
			return nil, false
		}
		if !maas.CanInvokeProject(orgRole, projectRole) {
			writeError(c, maas.ErrForbidden)
			return nil, false
		}
	}
	return principal, true
}

func etagMatches(ifNoneMatch, etag string) bool {
	ifNoneMatch = strings.TrimSpace(ifNoneMatch)
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	target := strings.TrimPrefix(etag, "W/")
	for candidate := range strings.SplitSeq(ifNoneMatch, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" {
			return true
		}
		if strings.TrimPrefix(candidate, "W/") == target {
			return true
		}
	}
	return false
}

// GET /maas/v1/jobs/:job
func (h *jobHandler) getJob(c *gin.Context) {
	principal, ok := requireProjectScopedPrincipal(c)
	if !ok {
		return
	}
	jobPublicID := strings.TrimSpace(c.Param("job"))
	if jobPublicID == "" {
		writeError(c, maas.ErrNotFound)
		return
	}
	job, err := maas.DefaultJobStatusCache().GetOrLoad(
		c.Request.Context(),
		principal.OrganizationID,
		principal.ProjectID,
		jobPublicID,
		func(ctx context.Context) (*maas.JobView, error) {
			return h.jobSvc.GetJob(ctx, principal.OrganizationID, principal.ProjectID, 0, jobPublicID)
		},
	)
	if err != nil {
		writeError(c, err)
		return
	}
	if principal.IsProjectKey() && job.ProjectKeyID != principal.ProjectKeyID {
		writeError(c, maas.ErrNotFound)
		return
	}

	etag := fmt.Sprintf(`W/"%s-v%d"`, job.ID, job.Version)
	c.Header("ETag", etag)
	c.Header("X-MaaS-Poll-After", strconv.Itoa(job.PollAfterSeconds))
	if etagMatches(c.GetHeader("If-None-Match"), etag) {
		c.Status(http.StatusNotModified)
		return
	}
	writeSuccess(c, http.StatusOK, job)
}

// POST /maas/v1/jobs/:job/cancel
func (h *jobHandler) cancelJob(c *gin.Context) {
	principal, ok := h.requireJobInvokePrincipal(c)
	if !ok {
		return
	}
	jobPublicID := strings.TrimSpace(c.Param("job"))
	if jobPublicID == "" {
		writeError(c, maas.ErrNotFound)
		return
	}
	var req cancelJobRequest
	if err := decodeOptionalJSONBody(c, &req); err != nil {
		writeError(c, err)
		return
	}
	var projectKeyID int64
	if principal.IsProjectKey() {
		projectKeyID = principal.ProjectKeyID
	}
	job, err := h.jobSvc.CancelJob(c.Request.Context(), maas.CancelJobInput{
		OrganizationID: principal.OrganizationID,
		ProjectID:      principal.ProjectID,
		ProjectKeyID:   projectKeyID,
		JobPublicID:    jobPublicID,
		Reason:         strings.TrimSpace(req.Reason),
	})
	if err != nil {
		writeError(c, err)
		return
	}
	maas.InvalidateJobStatusCache(c.Request.Context(), principal.OrganizationID, principal.ProjectID, job.ID)
	writeSuccess(c, http.StatusOK, job)
}

// POST /maas/v1/jobs/:job/retry
func (h *jobHandler) retryJob(c *gin.Context) {
	principal, ok := h.requireJobInvokePrincipal(c)
	if !ok {
		return
	}
	jobPublicID := strings.TrimSpace(c.Param("job"))
	if jobPublicID == "" {
		writeError(c, maas.ErrNotFound)
		return
	}
	idempotencyKey := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if idempotencyKey == "" {
		writeError(c, maas.ErrInvalidInput)
		return
	}
	job, err := h.jobSvc.RetryJob(c.Request.Context(), maas.RetryJobInput{
		Principal:      *principal,
		JobPublicID:    jobPublicID,
		IdempotencyKey: idempotencyKey,
		RequestID:      requestIDFromContext(c),
	})
	if err != nil {
		writeError(c, err)
		return
	}
	status := http.StatusCreated
	if job != nil && job.Replayed {
		status = http.StatusOK
	}
	writeSuccess(c, status, job)
}

type jobJSONScanResult struct {
	Empty  bool
	Fields map[string]json.RawMessage
}

func validateJobRequestJSONKeys(rawBody []byte) error {
	scanned, err := scanJobJSONObject(bytes.NewReader(rawBody), jobBillingDuplicateCheckKeys, map[string]struct{}{
		"parameters": {},
	})
	if err != nil {
		return err
	}
	if scanned.Empty {
		return errors.New("empty JSON request body")
	}
	if rawParams, hasParams := scanned.Fields["parameters"]; hasParams {
		trimmed := bytes.TrimSpace(rawParams)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			if trimmed[0] != '{' {
				return errors.New("parameters must be a JSON object")
			}
			if _, err := scanJobJSONObject(bytes.NewReader(trimmed), jobParametersDuplicateCheckKeys, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func scanJobJSONObject(r io.Reader, duplicateKeys map[string]struct{}, captureKeys map[string]struct{}) (*jobJSONScanResult, error) {
	br := bufio.NewReaderSize(r, 16*1024)
	res := &jobJSONScanResult{
		Fields: make(map[string]json.RawMessage, len(captureKeys)),
	}

	b, ok, err := jobJSONSkipWhitespace(br)
	if err != nil {
		return nil, err
	}
	if !ok {
		res.Empty = true
		return res, nil
	}
	if b != '{' {
		return nil, errors.New("JSON request body must be an object")
	}

	seen := make(map[string]struct{}, len(duplicateKeys))
	first := true
	for {
		b, ok, err = jobJSONSkipWhitespace(br)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, io.ErrUnexpectedEOF
		}
		if b == '}' {
			if !first {
				return nil, errors.New("trailing comma in JSON object")
			}
			break
		}
		if b != '"' {
			return nil, errors.New("expected JSON object key")
		}
		first = false

		key, oversizedKey, err := jobJSONReadKey(br)
		if err != nil {
			return nil, err
		}

		b, ok, err = jobJSONSkipWhitespace(br)
		if err != nil {
			return nil, err
		}
		if !ok || b != ':' {
			return nil, errors.New("expected ':' after JSON object key")
		}

		lowerKey := ""
		if !oversizedKey {
			lowerKey = foldJobJSONKey(key)
			if _, checkDup := duplicateKeys[lowerKey]; checkDup {
				if _, alreadySeen := seen[lowerKey]; alreadySeen {
					return nil, fmt.Errorf("duplicate JSON key %q", key)
				}
				seen[lowerKey] = struct{}{}
			}
		}

		if !oversizedKey {
			if _, capture := captureKeys[lowerKey]; capture {
				var buf bytes.Buffer
				if err := jobJSONScanValue(br, &buf, maxJSONBodyBytes, 0); err != nil {
					return nil, err
				}
				res.Fields[lowerKey] = json.RawMessage(buf.Bytes())
			} else if err := jobJSONScanValue(br, nil, 0, 0); err != nil {
				return nil, err
			}
		} else if err := jobJSONScanValue(br, nil, 0, 0); err != nil {
			return nil, err
		}

		b, ok, err = jobJSONSkipWhitespace(br)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, io.ErrUnexpectedEOF
		}
		if b == '}' {
			break
		}
		if b != ',' {
			return nil, errors.New("expected ',' or '}' in JSON object")
		}
		peek, err := jobJSONPeekNonWhitespace(br)
		if err != nil {
			return nil, err
		}
		if peek == '}' {
			return nil, errors.New("trailing comma in JSON object")
		}
		first = true
	}

	if _, extra, err := jobJSONSkipWhitespace(br); err != nil {
		return nil, err
	} else if extra {
		return nil, errors.New("unexpected trailing data after JSON object")
	}

	return res, nil
}

func jobJSONSkipWhitespace(br *bufio.Reader) (byte, bool, error) {
	for {
		b, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0, false, nil
			}
			return 0, false, err
		}
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			return b, true, nil
		}
	}
}

func jobJSONPeekNonWhitespace(br *bufio.Reader) (byte, error) {
	for {
		b, err := br.ReadByte()
		if err != nil {
			return 0, err
		}
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			if err := br.UnreadByte(); err != nil {
				return 0, err
			}
			return b, nil
		}
	}
}

func jobJSONReadKey(br *bufio.Reader) (string, bool, error) {
	raw := []byte{'"'}
	hasEscape := false
	oversized := false
	for {
		b, err := br.ReadByte()
		if err != nil {
			return "", false, io.ErrUnexpectedEOF
		}
		if b < 0x20 {
			return "", false, errors.New("invalid control character in JSON string")
		}
		if !oversized {
			if len(raw) < maxJobJSONKeyBytes {
				raw = append(raw, b)
			} else {
				oversized = true
			}
		}
		if b == '"' {
			break
		}
		if b == '\\' {
			hasEscape = true
			esc, err := br.ReadByte()
			if err != nil {
				return "", false, io.ErrUnexpectedEOF
			}
			if !oversized && len(raw) < maxJobJSONKeyBytes {
				raw = append(raw, esc)
			} else if len(raw) >= maxJobJSONKeyBytes {
				oversized = true
			}
			if esc == 'u' {
				for range 4 {
					hx, err := br.ReadByte()
					if err != nil {
						return "", false, io.ErrUnexpectedEOF
					}
					if !isJobJSONHexDigit(hx) {
						return "", false, errors.New("invalid unicode escape in JSON string")
					}
					if !oversized && len(raw) < maxJobJSONKeyBytes {
						raw = append(raw, hx)
					} else if len(raw) >= maxJobJSONKeyBytes {
						oversized = true
					}
				}
			} else if !isJobJSONSimpleEscape(esc) {
				return "", false, errors.New("invalid escape sequence in JSON string")
			}
		}
	}
	if oversized {
		return "", true, nil
	}
	if !hasEscape {
		return string(raw[1 : len(raw)-1]), false, nil
	}
	var decoded string
	if err := common.Unmarshal(raw, &decoded); err != nil {
		return "", false, err
	}
	return decoded, false, nil
}

func jobJSONWriteByte(out *bytes.Buffer, maxBytes int, c byte) error {
	if out == nil {
		return nil
	}
	if out.Len() >= maxBytes {
		return errors.New("JSON field exceeds maximum allowed length")
	}
	out.WriteByte(c)
	return nil
}

func jobJSONScanValue(br *bufio.Reader, out *bytes.Buffer, maxBytes int, depth int) error {
	if depth > maxJobJSONScanDepth {
		return errors.New("JSON nesting depth exceeded")
	}
	b, ok, err := jobJSONSkipWhitespace(br)
	if err != nil {
		return err
	}
	if !ok {
		return io.ErrUnexpectedEOF
	}

	switch b {
	case '"':
		if err := jobJSONWriteByte(out, maxBytes, b); err != nil {
			return err
		}
		return jobJSONScanStringBody(br, out, maxBytes)
	case '{':
		if err := jobJSONWriteByte(out, maxBytes, b); err != nil {
			return err
		}
		first := true
		for {
			nb, ok, err := jobJSONSkipWhitespace(br)
			if err != nil {
				return err
			}
			if !ok {
				return io.ErrUnexpectedEOF
			}
			if nb == '}' {
				if !first {
					return errors.New("trailing comma in JSON object")
				}
				return jobJSONWriteByte(out, maxBytes, nb)
			}
			if nb != '"' {
				return errors.New("expected JSON object key")
			}
			first = false
			if err := jobJSONWriteByte(out, maxBytes, nb); err != nil {
				return err
			}
			if err := jobJSONScanStringBody(br, out, maxBytes); err != nil {
				return err
			}
			colon, ok, err := jobJSONSkipWhitespace(br)
			if err != nil {
				return err
			}
			if !ok || colon != ':' {
				return errors.New("expected ':' in JSON object")
			}
			if err := jobJSONWriteByte(out, maxBytes, colon); err != nil {
				return err
			}
			if err := jobJSONScanValue(br, out, maxBytes, depth+1); err != nil {
				return err
			}
			sep, ok, err := jobJSONSkipWhitespace(br)
			if err != nil {
				return err
			}
			if !ok {
				return io.ErrUnexpectedEOF
			}
			if sep == '}' {
				return jobJSONWriteByte(out, maxBytes, sep)
			}
			if sep != ',' {
				return errors.New("expected ',' or '}' in JSON object")
			}
			if err := jobJSONWriteByte(out, maxBytes, sep); err != nil {
				return err
			}
			peek, err := jobJSONPeekNonWhitespace(br)
			if err != nil {
				return err
			}
			if peek == '}' {
				return errors.New("trailing comma in JSON object")
			}
			first = true
		}
	case '[':
		if err := jobJSONWriteByte(out, maxBytes, b); err != nil {
			return err
		}
		first := true
		for {
			nb, ok, err := jobJSONSkipWhitespace(br)
			if err != nil {
				return err
			}
			if !ok {
				return io.ErrUnexpectedEOF
			}
			if nb == ']' {
				if !first {
					return errors.New("trailing comma in JSON array")
				}
				return jobJSONWriteByte(out, maxBytes, nb)
			}
			if err := br.UnreadByte(); err != nil {
				return err
			}
			first = false
			if err := jobJSONScanValue(br, out, maxBytes, depth+1); err != nil {
				return err
			}
			sep, ok, err := jobJSONSkipWhitespace(br)
			if err != nil {
				return err
			}
			if !ok {
				return io.ErrUnexpectedEOF
			}
			if sep == ']' {
				return jobJSONWriteByte(out, maxBytes, sep)
			}
			if sep != ',' {
				return errors.New("expected ',' or ']' in JSON array")
			}
			if err := jobJSONWriteByte(out, maxBytes, sep); err != nil {
				return err
			}
			peek, err := jobJSONPeekNonWhitespace(br)
			if err != nil {
				return err
			}
			if peek == ']' {
				return errors.New("trailing comma in JSON array")
			}
			first = true
		}
	default:
		return jobJSONScanLiteralOrNumber(br, b, out, maxBytes)
	}
}

func jobJSONScanStringBody(br *bufio.Reader, out *bytes.Buffer, maxBytes int) error {
	for {
		b, err := br.ReadByte()
		if err != nil {
			return io.ErrUnexpectedEOF
		}
		if b < 0x20 {
			return errors.New("invalid control character in JSON string")
		}
		if err := jobJSONWriteByte(out, maxBytes, b); err != nil {
			return err
		}
		if b == '"' {
			return nil
		}
		if b == '\\' {
			esc, err := br.ReadByte()
			if err != nil {
				return io.ErrUnexpectedEOF
			}
			if err := jobJSONWriteByte(out, maxBytes, esc); err != nil {
				return err
			}
			if esc == 'u' {
				for range 4 {
					hx, err := br.ReadByte()
					if err != nil {
						return io.ErrUnexpectedEOF
					}
					if !isJobJSONHexDigit(hx) {
						return errors.New("invalid unicode escape in JSON string")
					}
					if err := jobJSONWriteByte(out, maxBytes, hx); err != nil {
						return err
					}
				}
			} else if !isJobJSONSimpleEscape(esc) {
				return errors.New("invalid escape sequence in JSON string")
			}
		}
	}
}

func jobJSONScanLiteralOrNumber(br *bufio.Reader, first byte, out *bytes.Buffer, maxBytes int) error {
	var expected string
	switch first {
	case 't':
		expected = "true"
	case 'f':
		expected = "false"
	case 'n':
		expected = "null"
	}
	if expected != "" {
		if err := jobJSONWriteByte(out, maxBytes, first); err != nil {
			return err
		}
		for i := 1; i < len(expected); i++ {
			nb, err := br.ReadByte()
			if err != nil || nb != expected[i] {
				return errors.New("invalid JSON literal")
			}
			if err := jobJSONWriteByte(out, maxBytes, nb); err != nil {
				return err
			}
		}
		nb, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if !isJobJSONDelimiterByte(nb) {
			return errors.New("invalid JSON literal")
		}
		return br.UnreadByte()
	}

	cur := first
	if cur == '-' {
		if err := jobJSONWriteByte(out, maxBytes, cur); err != nil {
			return err
		}
		nb, err := br.ReadByte()
		if err != nil {
			return errors.New("invalid JSON literal")
		}
		cur = nb
	}
	if cur == '0' {
		if err := jobJSONWriteByte(out, maxBytes, cur); err != nil {
			return err
		}
	} else if cur >= '1' && cur <= '9' {
		if err := jobJSONWriteByte(out, maxBytes, cur); err != nil {
			return err
		}
		for {
			nb, err := br.ReadByte()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			if nb >= '0' && nb <= '9' {
				if err := jobJSONWriteByte(out, maxBytes, nb); err != nil {
					return err
				}
				continue
			}
			if err := br.UnreadByte(); err != nil {
				return err
			}
			break
		}
	} else {
		return errors.New("invalid JSON literal")
	}

	nb, err := br.ReadByte()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if nb == '.' {
		if err := jobJSONWriteByte(out, maxBytes, nb); err != nil {
			return err
		}
		d, err := br.ReadByte()
		if err != nil || d < '0' || d > '9' {
			return errors.New("invalid JSON literal")
		}
		if err := jobJSONWriteByte(out, maxBytes, d); err != nil {
			return err
		}
		for {
			d, err = br.ReadByte()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			if d >= '0' && d <= '9' {
				if err := jobJSONWriteByte(out, maxBytes, d); err != nil {
					return err
				}
				continue
			}
			nb = d
			break
		}
	}

	if nb == 'e' || nb == 'E' {
		if err := jobJSONWriteByte(out, maxBytes, nb); err != nil {
			return err
		}
		e, err := br.ReadByte()
		if err != nil {
			return errors.New("invalid JSON literal")
		}
		if e == '+' || e == '-' {
			if err := jobJSONWriteByte(out, maxBytes, e); err != nil {
				return err
			}
			e, err = br.ReadByte()
			if err != nil {
				return errors.New("invalid JSON literal")
			}
		}
		if e < '0' || e > '9' {
			return errors.New("invalid JSON literal")
		}
		if err := jobJSONWriteByte(out, maxBytes, e); err != nil {
			return err
		}
		for {
			d, err := br.ReadByte()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			if d >= '0' && d <= '9' {
				if err := jobJSONWriteByte(out, maxBytes, d); err != nil {
					return err
				}
				continue
			}
			nb = d
			break
		}
	}

	if !isJobJSONDelimiterByte(nb) {
		return errors.New("invalid JSON literal")
	}
	return br.UnreadByte()
}

func foldJobJSONKey(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for _, r := range key {
		if r < utf8.RuneSelf {
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			b.WriteByte(byte(r))
			continue
		}
		best := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f >= 'a' && f <= 'z' {
				best = f
				break
			}
			if f >= 'A' && f <= 'Z' {
				best = f + ('a' - 'A')
				break
			}
			if f < best {
				best = f
			}
		}
		b.WriteRune(best)
	}
	return b.String()
}

func isJobJSONHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isJobJSONSimpleEscape(b byte) bool {
	switch b {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		return true
	default:
		return false
	}
}

func isJobJSONDelimiterByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == ',' || b == '}' || b == ']'
}
