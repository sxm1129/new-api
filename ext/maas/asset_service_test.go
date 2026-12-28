package maas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupAssetServiceTest(t *testing.T) (*AssetService, *LocalPrivateAssetStorage, *time.Time) {
	t.Helper()
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	storage, err := NewLocalPrivateAssetStorage(t.TempDir())
	require.NoError(t, err)

	now := time.Unix(1_760_000_000, 0).UTC()
	svc := NewAssetService(db, storage, func() time.Time { return now })
	return svc, storage, &now
}

func TestAssetServiceUploadDownloadAndDeleteGuard(t *testing.T) {
	ctx := context.Background()
	svc, _, now := setupAssetServiceTest(t)

	const (
		orgID  int64 = 101
		projID int64 = 202
		userID int   = 303
	)

	// 1. Create upload intent.
	intent, err := svc.CreateUploadIntent(ctx, CreateUploadIntentInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		OwnerUserID:    userID,
		Kind:           AssetKindInput,
		MimeType:       "image/png",
		SizeBytes:      128,
	})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(intent.Asset.PublicID, PrefixAsset))
	assert.Equal(t, DeliveryStatePending, intent.Asset.DeliveryState)
	assert.Equal(t, AssetValidationPending, intent.Asset.ValidationState)
	assert.Equal(t, now.Unix()+int64(DefaultAssetUploadTokenTTL.Seconds()), intent.ExpiresAt)
	assert.NotEmpty(t, intent.UploadToken)
	assert.Contains(t, intent.UploadURL, intent.Asset.PublicID)

	// Download URL must fail before upload is completed.
	_, err = svc.CreateDownloadURL(ctx, CreateDownloadURLInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		AssetPublicID:  intent.Asset.PublicID,
		Audience:       AssetDownloadAudienceUser,
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))

	// CompleteUpload must fail before bytes are uploaded.
	_, err = svc.CompleteUpload(ctx, CompleteUploadInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		AssetPublicID:  intent.Asset.PublicID,
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))

	// 2. Signed upload with tampered token must fail.
	payload := []byte("png-binary-payload-hello-maas-p3")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	_, err = svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken+"tamper", bytes.NewReader(payload), "image/png")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrUnauthorized))

	// Valid signed upload succeeds.
	uploaded, err := svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, bytes.NewReader(payload), "image/png; charset=binary")
	require.NoError(t, err)
	assert.Equal(t, int64(len(payload)), uploaded.SizeBytes)
	assert.Equal(t, wantSHA, uploaded.SHA256)
	assert.Equal(t, "image/png", uploaded.MimeType)
	assert.Equal(t, DeliveryStateReady, uploaded.DeliveryState)
	assert.Equal(t, AssetValidationValidated, uploaded.ValidationState)

	// Upload token cannot be used for download.
	_, _, err = svc.OpenSignedDownload(ctx, intent.Asset.PublicID, intent.UploadToken)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrUnauthorized))

	// 3. CompleteUpload with wrong SHA256 fails; with matching SHA256 updates dimensions.
	_, err = svc.CompleteUpload(ctx, CompleteUploadInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		AssetPublicID:  intent.Asset.PublicID,
		SHA256:         strings.Repeat("0", 64),
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))

	completed, err := svc.CompleteUpload(ctx, CompleteUploadInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		AssetPublicID:  intent.Asset.PublicID,
		SHA256:         wantSHA,
		Width:          1024,
		Height:         768,
	})
	require.NoError(t, err)
	assert.Equal(t, 1024, completed.Width)
	assert.Equal(t, 768, completed.Height)
	assert.Equal(t, DeliveryStateReady, completed.DeliveryState)

	// GetAsset and ListAssets return the asset; other tenant cannot see it.
	fetched, err := svc.GetAsset(ctx, orgID, projID, intent.Asset.PublicID)
	require.NoError(t, err)
	assert.Equal(t, completed.PublicID, fetched.PublicID)
	assert.Equal(t, 1024, fetched.Width)

	_, err = svc.GetAsset(ctx, orgID+1, projID, intent.Asset.PublicID)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNotFound))

	page, err := svc.ListAssets(ctx, ListAssetsInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		Kind:           AssetKindInput,
		Page:           PageRequest{Page: 1, Size: 10},
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, completed.PublicID, page.Items[0].PublicID)

	// 4. CreateDownloadURL: user vs supplier have distinct TTLs (5m vs 15m).
	userDL, err := svc.CreateDownloadURL(ctx, CreateDownloadURLInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		AssetPublicID:  intent.Asset.PublicID,
		Audience:       AssetDownloadAudienceUser,
	})
	require.NoError(t, err)
	assert.Equal(t, AssetDownloadAudienceUser, userDL.Audience)
	assert.Equal(t, now.Unix()+int64(DefaultAssetUserDownloadTokenTTL.Seconds()), userDL.ExpiresAt)

	supplierDL, err := svc.CreateDownloadURL(ctx, CreateDownloadURLInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		AssetPublicID:  intent.Asset.PublicID,
		Audience:       AssetDownloadAudienceSupplier,
	})
	require.NoError(t, err)
	assert.Equal(t, AssetDownloadAudienceSupplier, supplierDL.Audience)
	assert.Equal(t, now.Unix()+int64(DefaultAssetSupplierDownloadTokenTTL.Seconds()), supplierDL.ExpiresAt)
	assert.Greater(t, supplierDL.ExpiresAt, userDL.ExpiresAt)

	// Invalid audience rejected.
	_, err = svc.CreateDownloadURL(ctx, CreateDownloadURLInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		AssetPublicID:  intent.Asset.PublicID,
		Audience:       "public",
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrInvalidInput))

	// OpenSignedDownload streams exact bytes for both user and supplier tokens.
	rc, assetRow, err := svc.OpenSignedDownload(ctx, intent.Asset.PublicID, userDL.Token)
	require.NoError(t, err)
	gotBytes, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	assert.Equal(t, payload, gotBytes)
	assert.Equal(t, completed.ID, assetRow.ID)

	// Advance clock by 6 minutes: user token (5m) is expired, supplier token (15m) still works.
	*now = now.Add(6 * time.Minute)
	_, _, err = svc.OpenSignedDownload(ctx, intent.Asset.PublicID, userDL.Token)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrUnauthorized))

	rc2, _, err := svc.OpenSignedDownload(ctx, intent.Asset.PublicID, supplierDL.Token)
	require.NoError(t, err)
	gotBytes2, err := io.ReadAll(rc2)
	require.NoError(t, rc2.Close())
	require.NoError(t, err)
	assert.Equal(t, payload, gotBytes2)

	// 5. Link asset to a non-terminal operation -> DeleteAsset MUST fail with ErrConflict.
	opPubID, err := NewPublicID(opPublicIDPrefix)
	require.NoError(t, err)
	op := Operation{
		PublicID:       opPubID,
		RootRequestID:  "req_root_1",
		RequestID:      "req_1",
		OrganizationID: orgID,
		ProjectID:      projID,
		OperationType:  OperationImageGenerate,
		Scenario:       DefaultScenario,
		RequestedModel: "acme-image-v1",
		PayloadHash:    SHA256Hex("img-req"),
		ExecutionState: ExecStateRunning,
		DeliveryState:  DeliveryStatePending,
		FundingState:   FundingStateReserved,
		CreatedAt:      now.Unix(),
		UpdatedAt:      now.Unix(),
	}
	require.NoError(t, svc.db.Create(&op).Error)

	require.NoError(t, svc.AttachOperationAssetTx(svc.db, op.ID, completed.ID, OperationAssetRoleInput, 0, 0))
	// Duplicate attach must fail with ErrConflict.
	err = svc.AttachOperationAssetTx(svc.db, op.ID, completed.ID, OperationAssetRoleInput, 0, 0)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))

	opAssets, err := svc.ListOperationAssets(ctx, op.ID)
	require.NoError(t, err)
	require.Len(t, opAssets, 1)
	assert.Equal(t, completed.PublicID, opAssets[0].AssetPublicID)
	assert.Equal(t, OperationAssetRoleInput, opAssets[0].Role)

	// Active operation blocks deletion.
	err = svc.DeleteAsset(ctx, orgID, projID, completed.PublicID)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))

	// 6. Once operation reaches terminal state, DeleteAsset succeeds.
	require.NoError(t, svc.db.Model(&Operation{}).Where("id = ?", op.ID).Update("execution_state", ExecStateSucceeded).Error)
	require.NoError(t, svc.DeleteAsset(ctx, orgID, projID, completed.PublicID))

	// Subsequent GetAsset, DeleteAsset, and OpenSignedDownload return ErrNotFound.
	_, err = svc.GetAsset(ctx, orgID, projID, completed.PublicID)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNotFound))

	err = svc.DeleteAsset(ctx, orgID, projID, completed.PublicID)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNotFound))

	_, _, err = svc.OpenSignedDownload(ctx, completed.PublicID, supplierDL.Token)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNotFound))
}

func TestLocalPrivateAssetStorageSecurityAndBounds(t *testing.T) {
	ctx := context.Background()
	storage, err := NewLocalPrivateAssetStorage(t.TempDir())
	require.NoError(t, err)

	badKeys := []string{
		"",
		"/etc/passwd",
		"../escape",
		"org_1/../../escape",
		"org_1\\proj_1\\file",
		"org_1/file\x00name",
		".",
		"..",
	}
	for _, key := range badKeys {
		_, _, err := storage.Put(ctx, key, strings.NewReader("data"), 1024)
		assert.ErrorIs(t, err, ErrInvalidInput, "Put must reject traversal/invalid key %q", key)
		_, err = storage.Open(ctx, key)
		assert.ErrorIs(t, err, ErrInvalidInput, "Open must reject traversal/invalid key %q", key)
		err = storage.Delete(ctx, key)
		assert.ErrorIs(t, err, ErrInvalidInput, "Delete must reject traversal/invalid key %q", key)
	}

	// Bounded streaming copy rejects oversize payloads.
	_, _, err = storage.Put(ctx, "org_1/proj_1/too-large", bytes.NewReader(bytes.Repeat([]byte("a"), 17)), 16)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidInput)

	// Exact maxBytes succeeds.
	size, digest, err := storage.Put(ctx, "org_1/proj_1/exact", bytes.NewReader(bytes.Repeat([]byte("a"), 16)), 16)
	require.NoError(t, err)
	assert.Equal(t, int64(16), size)
	assert.Len(t, digest, 64)
}

func TestTransferExternalURLGuards(t *testing.T) {
	ctx := context.Background()
	storage, err := NewLocalPrivateAssetStorage(t.TempDir())
	require.NoError(t, err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("fake-image"))
	}))
	defer srv.Close()

	// Disabled by default.
	t.Setenv("MAAS_ALLOW_EXTERNAL_ASSET_FETCH", "false")
	_, err = TransferExternalURL(ctx, storage, "org_1/proj_1/ext", srv.URL, 1024)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrForbidden)

	// Even when enabled, loopback / private IPs MUST be blocked.
	t.Setenv("MAAS_ALLOW_EXTERNAL_ASSET_FETCH", "true")
	_, err = TransferExternalURL(ctx, storage, "org_1/proj_1/ext", srv.URL, 1024)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrForbidden)

	// Non-http/https schemes are rejected.
	_, err = TransferExternalURL(ctx, storage, "org_1/proj_1/ext", "file:///etc/passwd", 1024)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidInput)
}

func TestAssetServiceXSSMimeAllowlistRejection(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := setupAssetServiceTest(t)

	const (
		orgID  int64 = 110
		projID int64 = 210
		userID int   = 310
	)

	disallowed := []string{
		"text/html",
		"text/html; charset=utf-8",
		"image/svg+xml",
		"application/javascript",
		"text/javascript",
		"application/xhtml+xml",
	}

	// CreateUploadIntent must reject all disallowed MIME types.
	for _, mt := range disallowed {
		_, err := svc.CreateUploadIntent(ctx, CreateUploadIntentInput{
			OrganizationID: orgID,
			ProjectID:      projID,
			OwnerUserID:    userID,
			MimeType:       mt,
		})
		require.Error(t, err, "CreateUploadIntent must reject %q", mt)
		assert.ErrorIs(t, err, ErrInvalidInput, "CreateUploadIntent must return ErrInvalidInput for %q", mt)
	}

	// Create a valid intent to test PutSignedUpload and CompleteUpload MIME rejection.
	intent, err := svc.CreateUploadIntent(ctx, CreateUploadIntentInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		OwnerUserID:    userID,
		MimeType:       "image/png",
	})
	require.NoError(t, err)

	for _, mt := range disallowed {
		_, err := svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, strings.NewReader("payload"), mt)
		require.Error(t, err, "PutSignedUpload must reject %q", mt)
		assert.ErrorIs(t, err, ErrInvalidInput, "PutSignedUpload must return ErrInvalidInput for %q", mt)
	}

	// Valid upload still succeeds after rejected attempts.
	_, err = svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, strings.NewReader("valid-png-bytes"), "image/png")
	require.NoError(t, err)

	for _, mt := range disallowed {
		_, err := svc.CompleteUpload(ctx, CompleteUploadInput{
			OrganizationID: orgID,
			ProjectID:      projID,
			AssetPublicID:  intent.Asset.PublicID,
			MimeType:       mt,
		})
		require.Error(t, err, "CompleteUpload must reject %q", mt)
		assert.ErrorIs(t, err, ErrInvalidInput, "CompleteUpload must return ErrInvalidInput for %q", mt)
	}

	// Valid MIME update in CompleteUpload succeeds.
	completed, err := svc.CompleteUpload(ctx, CompleteUploadInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		AssetPublicID:  intent.Asset.PublicID,
		MimeType:       "image/webp",
	})
	require.NoError(t, err)
	assert.Equal(t, "image/webp", completed.MimeType)
}

type gatedReader struct {
	data    []byte
	offset  int
	started chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (g *gatedReader) Read(p []byte) (int, error) {
	g.once.Do(func() {
		close(g.started)
		<-g.release
	})
	if g.offset >= len(g.data) {
		return 0, io.EOF
	}
	n := copy(p, g.data[g.offset:])
	g.offset += n
	return n, nil
}

func TestAssetServiceConcurrentUploadPreservesCommittedFile(t *testing.T) {
	ctx := context.Background()
	svc, storage, _ := setupAssetServiceTest(t)

	const (
		orgID  int64 = 120
		projID int64 = 220
		userID int   = 320
	)

	intent, err := svc.CreateUploadIntent(ctx, CreateUploadIntentInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		OwnerUserID:    userID,
		MimeType:       "image/png",
	})
	require.NoError(t, err)

	payloadA := []byte("committed-payload-alpha-1234567890")
	payloadB := []byte("racing-payload-beta-0987654321")

	// Simulate a slow/racing second PUT that passes the initial non-locked pending check
	// and starts streaming into its staging file before the first PUT commits.
	started := make(chan struct{})
	release := make(chan struct{})
	slowBody := &gatedReader{
		data:    payloadB,
		started: started,
		release: release,
	}

	var wg sync.WaitGroup
	var errB error
	wg.Go(func() {
		_, errB = svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, slowBody, "image/png")
	})

	// Wait until upload B has passed the initial pending check and begun streaming.
	<-started

	// Commit upload A completely while upload B is paused mid-stream.
	uploadedA, err := svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, bytes.NewReader(payloadA), "image/png")
	require.NoError(t, err)
	assert.Equal(t, DeliveryStateReady, uploadedA.DeliveryState)

	// Now let upload B finish streaming its staging file and hit the locked state check.
	close(release)
	wg.Wait()

	require.Error(t, errB)
	assert.ErrorIs(t, errB, ErrConflict)

	// A direct retried PUT after ready must also fail with ErrConflict without touching the file.
	_, errRetry := svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, bytes.NewReader(payloadB), "image/png")
	require.Error(t, errRetry)
	assert.ErrorIs(t, errRetry, ErrConflict)

	// The committed file must still exist with payloadA intact.
	dl, err := svc.CreateDownloadURL(ctx, CreateDownloadURLInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		AssetPublicID:  intent.Asset.PublicID,
		Audience:       AssetDownloadAudienceUser,
	})
	require.NoError(t, err)
	rc, _, err := svc.OpenSignedDownload(ctx, intent.Asset.PublicID, dl.Token)
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	assert.Equal(t, payloadA, got)

	// No temporary staging files should be left behind.
	assetDir := filepath.Join(storage.baseDir, "org_120", "proj_220")
	entries, err := os.ReadDir(assetDir)
	require.NoError(t, err)
	for _, entry := range entries {
		assert.NotContains(t, entry.Name(), ".tmp.", "staging file should be cleaned up: %s", entry.Name())
	}
}

func TestAssetServiceProjectKeyIsolation(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := setupAssetServiceTest(t)

	const (
		orgID  int64 = 130
		projID int64 = 230
		key1ID int64 = 1001
		key2ID int64 = 1002
	)

	createReadyAsset := func(keyID int64, body string) *AssetView {
		intent, err := svc.CreateUploadIntent(ctx, CreateUploadIntentInput{
			OrganizationID: orgID,
			ProjectID:      projID,
			ProjectKeyID:   keyID,
			MimeType:       "image/png",
		})
		require.NoError(t, err)
		uploaded, err := svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, strings.NewReader(body), "image/png")
		require.NoError(t, err)
		return uploaded
	}

	asset1 := createReadyAsset(key1ID, "key1-bytes")
	asset2 := createReadyAsset(key2ID, "key2-bytes")

	// ListAssets scoped to key1 returns only asset1; scoped to key2 returns only asset2.
	page1, err := svc.ListAssets(ctx, ListAssetsInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		ProjectKeyID:   key1ID,
		Page:           PageRequest{Page: 1, Size: 10},
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), page1.Total)
	require.Len(t, page1.Items, 1)
	assert.Equal(t, asset1.PublicID, page1.Items[0].PublicID)

	// Unscoped (session) ListAssets sees both.
	pageAll, err := svc.ListAssets(ctx, ListAssetsInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		Page:           PageRequest{Page: 1, Size: 10},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), pageAll.Total)

	// Cross-key GetAsset, CompleteUpload, CreateDownloadURL, DeleteAsset all return ErrNotFound.
	_, err = svc.GetAsset(ctx, orgID, projID, asset1.PublicID, key2ID)
	assert.ErrorIs(t, err, ErrNotFound)

	_, err = svc.CompleteUpload(ctx, CompleteUploadInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		ProjectKeyID:   key2ID,
		AssetPublicID:  asset1.PublicID,
		Width:          64,
	})
	assert.ErrorIs(t, err, ErrNotFound)

	_, err = svc.CreateDownloadURL(ctx, CreateDownloadURLInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		ProjectKeyID:   key2ID,
		AssetPublicID:  asset1.PublicID,
		Audience:       AssetDownloadAudienceUser,
	})
	assert.ErrorIs(t, err, ErrNotFound)

	err = svc.DeleteAsset(ctx, orgID, projID, asset1.PublicID, key2ID)
	assert.ErrorIs(t, err, ErrNotFound)

	// Owning key can Get, Complete, CreateDownloadURL, and Delete its own asset.
	fetched, err := svc.GetAsset(ctx, orgID, projID, asset1.PublicID, key1ID)
	require.NoError(t, err)
	assert.Equal(t, asset1.PublicID, fetched.PublicID)

	_, err = svc.CompleteUpload(ctx, CompleteUploadInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		ProjectKeyID:   key1ID,
		AssetPublicID:  asset1.PublicID,
		Width:          128,
	})
	require.NoError(t, err)

	_, err = svc.CreateDownloadURL(ctx, CreateDownloadURLInput{
		OrganizationID: orgID,
		ProjectID:      projID,
		ProjectKeyID:   key1ID,
		AssetPublicID:  asset1.PublicID,
		Audience:       AssetDownloadAudienceUser,
	})
	require.NoError(t, err)

	require.NoError(t, svc.DeleteAsset(ctx, orgID, projID, asset1.PublicID, key1ID))
	// asset2 remains untouched.
	_, err = svc.GetAsset(ctx, orgID, projID, asset2.PublicID, key2ID)
	require.NoError(t, err)
}

func TestAssetStorageSecurityHardening(t *testing.T) {
	// Signing secret is domain-separated with SHA-256("maas:asset-token:v1:" + raw).
	raw := []byte("shared-session-secret")
	derived := resolveAssetSigningSecret(raw)
	want := sha256.Sum256(append([]byte("maas:asset-token:v1:"), raw...))
	assert.Equal(t, want[:], derived)
	assert.NotEqual(t, raw, derived)

	// Expanded SSRF IP blocklist.
	blockedIPs := []string{
		"0.0.0.1",
		"100.64.0.1",
		"198.18.0.1",
		"198.19.255.254",
		"240.0.0.1",
		"255.255.255.255",
		"64:ff9b::1.2.3.4",
		"127.0.0.1",
		"10.0.0.1",
		"169.254.169.254",
	}
	for _, s := range blockedIPs {
		assert.True(t, isBlockedExternalIP(net.ParseIP(s)), "expected %s to be blocked", s)
	}
	assert.False(t, isBlockedExternalIP(net.ParseIP("8.8.8.8")))
}

func TestDeleteAssetProtectsOutcomeUnknownOperations(t *testing.T) {
	ctx := context.Background()
	svc, _, now := setupAssetServiceTest(t)

	const (
		orgID  int64 = 101
		projID int64 = 202
		userID int   = 303
	)

	createReadyAsset := func(kind string) *AssetView {
		intent, err := svc.CreateUploadIntent(ctx, CreateUploadIntentInput{
			OrganizationID: orgID,
			ProjectID:      projID,
			OwnerUserID:    userID,
			Kind:           kind,
			MimeType:       "image/png",
			SizeBytes:      16,
		})
		require.NoError(t, err)
		uploaded, err := svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, bytes.NewReader([]byte("outcome-unknown!")), "image/png")
		require.NoError(t, err)
		return uploaded
	}

	inputAsset := createReadyAsset(AssetKindInput)
	outputAsset := createReadyAsset(AssetKindOutput)

	opPubID, err := NewPublicID(opPublicIDPrefix)
	require.NoError(t, err)
	op := Operation{
		PublicID:       opPubID,
		RootRequestID:  "req_root_unknown",
		RequestID:      "req_unknown",
		OrganizationID: orgID,
		ProjectID:      projID,
		OperationType:  OperationVideoGenerate,
		Scenario:       DefaultScenario,
		RequestedModel: "acme-video-v1",
		PayloadHash:    SHA256Hex("vid-req-unknown"),
		ExecutionState: ExecStateOutcomeUnknown,
		DeliveryState:  DeliveryStatePending,
		FundingState:   FundingStateReconciliationRequired,
		CreatedAt:      now.Unix(),
		UpdatedAt:      now.Unix(),
	}
	require.NoError(t, svc.db.Create(&op).Error)
	require.NoError(t, svc.AttachOperationAssetTx(svc.db, op.ID, inputAsset.ID, OperationAssetRoleInput, 0, 0))
	require.NoError(t, svc.AttachOperationAssetTx(svc.db, op.ID, outputAsset.ID, OperationAssetRoleOutput, 0, 0))

	// Both input and output assets must be protected while execution_state is outcome_unknown.
	err = svc.DeleteAsset(ctx, orgID, projID, inputAsset.PublicID)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))

	err = svc.DeleteAsset(ctx, orgID, projID, outputAsset.PublicID)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))

	// Once reconciled to a deletable terminal state (failed/succeeded/cancelled), deletion succeeds.
	require.NoError(t, svc.db.Model(&Operation{}).Where("id = ?", op.ID).Update("execution_state", ExecStateFailed).Error)
	require.NoError(t, svc.DeleteAsset(ctx, orgID, projID, inputAsset.PublicID))
	require.NoError(t, svc.DeleteAsset(ctx, orgID, projID, outputAsset.PublicID))
}

type hookableRenameStorage struct {
	*LocalPrivateAssetStorage
	onRename func(srcKey, dstKey string) error
	onDelete func(key string) error
}

func (s *hookableRenameStorage) Rename(ctx context.Context, srcKey, dstKey string) error {
	if s.onRename != nil {
		if err := s.onRename(srcKey, dstKey); err != nil {
			return err
		}
	}
	return s.LocalPrivateAssetStorage.Rename(ctx, srcKey, dstKey)
}

func (s *hookableRenameStorage) Delete(ctx context.Context, key string) error {
	if s.onDelete != nil {
		if err := s.onDelete(key); err != nil {
			return err
		}
	}
	return s.LocalPrivateAssetStorage.Delete(ctx, key)
}

func TestAssetStorageSymlinkContainmentSecretChainAndOutOfTxUploadDelete(t *testing.T) {
	ctx := context.Background()

	// 1. Symlink traversal containment via os.OpenRoot.
	baseDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	require.NoError(t, os.WriteFile(outsideFile, []byte("top-secret-outside"), 0o600))

	storage, err := NewLocalPrivateAssetStorage(baseDir)
	require.NoError(t, err)

	// Directory symlink escaping baseDir.
	require.NoError(t, os.Symlink(outsideDir, filepath.Join(baseDir, "org_escape")))
	_, err = storage.Open(ctx, "org_escape/secret.txt")
	require.ErrorIs(t, err, ErrInvalidInput)
	_, _, err = storage.Put(ctx, "org_escape/pwn.txt", strings.NewReader("overwrite"), 1024)
	require.ErrorIs(t, err, ErrInvalidInput)
	err = storage.Delete(ctx, "org_escape/secret.txt")
	require.ErrorIs(t, err, ErrInvalidInput)
	// Outside file must remain untouched.
	gotOutside, err := os.ReadFile(outsideFile)
	require.NoError(t, err)
	assert.Equal(t, "top-secret-outside", string(gotOutside))

	// File symlink inside a valid directory pointing outside baseDir.
	require.NoError(t, os.MkdirAll(filepath.Join(baseDir, "org_1", "proj_1"), 0o700))
	require.NoError(t, os.Symlink(outsideFile, filepath.Join(baseDir, "org_1", "proj_1", "sym_asset")))
	_, err = storage.Open(ctx, "org_1/proj_1/sym_asset")
	require.ErrorIs(t, err, ErrInvalidInput)
	_, _, err = storage.Put(ctx, "org_1/proj_1/sym_asset", strings.NewReader("overwrite"), 1024)
	require.ErrorIs(t, err, ErrInvalidInput)

	// 2. Signing secret resolution chain: MAAS_ASSET_SIGNING_SECRET > CRYPTO_SECRET > common.CryptoSecret > SESSION_SECRET > ephemeral.
	origCrypto := common.CryptoSecret
	origSession := common.SessionSecret
	t.Cleanup(func() {
		common.CryptoSecret = origCrypto
		common.SessionSecret = origSession
	})
	common.CryptoSecret = ""
	common.SessionSecret = ""

	t.Setenv("MAAS_ASSET_SIGNING_SECRET", "")
	t.Setenv("SESSION_SECRET", "env-session-secret")
	t.Setenv("CRYPTO_SECRET", "")
	wantSession := sha256.Sum256([]byte(assetSigningSecretDomain + "env-session-secret"))
	assert.Equal(t, wantSession[:], resolveAssetSigningSecret(nil))

	common.CryptoSecret = "common-crypto-fallback"
	wantCommon := sha256.Sum256([]byte(assetSigningSecretDomain + "common-crypto-fallback"))
	assert.Equal(t, wantCommon[:], resolveAssetSigningSecret(nil), "common.CryptoSecret must take precedence over SESSION_SECRET")

	t.Setenv("CRYPTO_SECRET", "env-crypto-secret")
	wantCrypto := sha256.Sum256([]byte(assetSigningSecretDomain + "env-crypto-secret"))
	assert.Equal(t, wantCrypto[:], resolveAssetSigningSecret(nil))

	// Rotating SESSION_SECRET must not change the derived secret when CRYPTO_SECRET is configured.
	t.Setenv("SESSION_SECRET", "rotated-session-secret")
	assert.Equal(t, wantCrypto[:], resolveAssetSigningSecret(nil))

	t.Setenv("MAAS_ASSET_SIGNING_SECRET", "env-maas-secret")
	wantMaaS := sha256.Sum256([]byte(assetSigningSecretDomain + "env-maas-secret"))
	assert.Equal(t, wantMaaS[:], resolveAssetSigningSecret(nil))

	// 3. DefaultAssetStorage defaults to persistent data/maas-assets (not os.TempDir) and respects MAAS_ASSET_LOCAL_DIR.
	t.Setenv("MAAS_ASSET_STORAGE_DIR", "")
	t.Setenv("MAAS_ASSET_LOCAL_DIR", "")
	defStore, ok := DefaultAssetStorage().(*LocalPrivateAssetStorage)
	require.True(t, ok)
	assert.True(t, strings.HasSuffix(filepath.ToSlash(defStore.baseDir), "data/maas-assets"))

	localDir := t.TempDir()
	t.Setenv("MAAS_ASSET_LOCAL_DIR", localDir)
	envStore, ok := DefaultAssetStorage().(*LocalPrivateAssetStorage)
	require.True(t, ok)
	assert.Equal(t, localDir, envStore.baseDir)

	// 4. PutSignedUpload executes Rename outside DB tx (observing transferring state) and reverts to pending on move failure;
	// DeleteAsset keeps retryable "deleting" state when storage.Delete fails and GC finishes reclamation.
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))
	now := time.Unix(1_760_000_000, 0).UTC()
	hookStore := &hookableRenameStorage{LocalPrivateAssetStorage: storage}
	svc := NewAssetService(db, hookStore, func() time.Time { return now })

	intent, err := svc.CreateUploadIntent(ctx, CreateUploadIntentInput{
		OrganizationID: 77,
		ProjectID:      88,
		OwnerUserID:    99,
		MimeType:       "image/png",
	})
	require.NoError(t, err)

	// First upload attempt: fail Rename and verify DB state during Rename was "transferring" (tx already committed).
	var stateDuringRename string
	hookStore.onRename = func(_, _ string) error {
		var row Asset
		require.NoError(t, db.First(&row, intent.Asset.ID).Error)
		stateDuringRename = row.DeliveryState
		return errors.New("simulated rename I/O failure")
	}
	_, err = svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, strings.NewReader("payload-1"), "image/png")
	require.Error(t, err)
	assert.Equal(t, DeliveryStateTransferring, stateDuringRename, "Rename must run outside Phase 1 DB tx after pending->transferring commits")

	var reverted Asset
	require.NoError(t, db.First(&reverted, intent.Asset.ID).Error)
	assert.Equal(t, DeliveryStatePending, reverted.DeliveryState, "failed storage move must revert asset to pending for retry")

	// Retry upload succeeds once storage recovers.
	hookStore.onRename = nil
	uploaded, err := svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, strings.NewReader("payload-ok"), "image/png")
	require.NoError(t, err)
	assert.Equal(t, DeliveryStateReady, uploaded.DeliveryState)

	// DeleteAsset with storage.Delete failure leaves asset in retryable "deleting" state and hides it from reads.
	hookStore.onDelete = func(_ string) error {
		return errors.New("transient storage delete failure")
	}
	require.NoError(t, svc.DeleteAsset(ctx, 77, 88, uploaded.PublicID))

	var deletingRow Asset
	require.NoError(t, db.First(&deletingRow, uploaded.ID).Error)
	assert.Equal(t, assetDeliveryStateDeleting, deletingRow.DeliveryState)
	assert.Greater(t, deletingRow.DeletedAt, int64(0))

	_, err = svc.GetAsset(ctx, 77, 88, uploaded.PublicID)
	assert.ErrorIs(t, err, ErrNotFound)

	// Once storage recovers, GC retries "deleting" asset, deletes physical file, and finalizes DeliveryStateDeleted.
	hookStore.onDelete = nil
	reclaimed, err := runExpiredAssetGCTickWithStorage(ctx, db, hookStore, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, reclaimed)

	var finalizedRow Asset
	require.NoError(t, db.First(&finalizedRow, uploaded.ID).Error)
	assert.Equal(t, DeliveryStateDeleted, finalizedRow.DeliveryState)
	_, openErr := storage.Open(ctx, finalizedRow.StorageKey)
	assert.ErrorIs(t, openErr, ErrNotFound)
}

func TestAssetGA11_TTLBoundsStaleRetryTmpCleanupStorageCacheAndDualStackDial(t *testing.T) {
	ctx := context.Background()
	svc, storage, now := setupAssetServiceTest(t)

	// 1. CreateUploadIntent enforces 0 <= TTL <= MaxAssetRetentionTTL (30d).
	_, err := svc.CreateUploadIntent(ctx, CreateUploadIntentInput{
		OrganizationID: 1,
		ProjectID:      2,
		MimeType:       "image/png",
		TTL:            -time.Second,
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	_, err = svc.CreateUploadIntent(ctx, CreateUploadIntentInput{
		OrganizationID: 1,
		ProjectID:      2,
		MimeType:       "image/png",
		TTL:            MaxAssetRetentionTTL + time.Second,
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	intent, err := svc.CreateUploadIntent(ctx, CreateUploadIntentInput{
		OrganizationID: 1,
		ProjectID:      2,
		MimeType:       "image/png",
		TTL:            MaxAssetRetentionTTL,
	})
	require.NoError(t, err)
	assert.Equal(t, now.Unix()+int64(MaxAssetRetentionTTL.Seconds()), intent.Asset.ExpiresAt)

	// 2. PutSignedUpload reclaims crashed transferring slot after 120s (< 600s upload token TTL).
	require.NoError(t, svc.db.Model(&Asset{}).
		Where("id = ?", intent.Asset.ID).
		Updates(map[string]any{
			"delivery_state": DeliveryStateTransferring,
			"updated_at":     now.Unix(),
		}).Error)

	// At +60s it is still active -> ErrConflict.
	*now = now.Add(60 * time.Second)
	_, err = svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, strings.NewReader("retry-early"), "image/png")
	require.ErrorIs(t, err, ErrConflict)

	// At +125s (>= 120s, well within 600s token TTL) retry with same upload token succeeds.
	*now = now.Add(65 * time.Second)
	uploaded, err := svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, strings.NewReader("retry-ok"), "image/png")
	require.NoError(t, err)
	assert.Equal(t, DeliveryStateReady, uploaded.DeliveryState)

	// 3. DeleteAsset removes orphaned .tmp.<hex> and .staging sibling files.
	var assetRow Asset
	require.NoError(t, svc.db.First(&assetRow, uploaded.ID).Error)
	_, _, err = storage.Put(ctx, assetRow.StorageKey+".tmp.deadbeef", strings.NewReader("orphan-tmp"), 1024)
	require.NoError(t, err)
	_, _, err = storage.Put(ctx, assetRow.StorageKey+".staging", strings.NewReader("orphan-staging"), 1024)
	require.NoError(t, err)

	require.NoError(t, svc.DeleteAsset(ctx, 1, 2, uploaded.PublicID))
	_, openErr := storage.Open(ctx, assetRow.StorageKey+".tmp.deadbeef")
	assert.ErrorIs(t, openErr, ErrNotFound)
	_, openErr = storage.Open(ctx, assetRow.StorageKey+".staging")
	assert.ErrorIs(t, openErr, ErrNotFound)

	// 4. DefaultAssetStorage caches instance when env dir is unchanged and refreshes on env change.
	dirA := t.TempDir()
	t.Setenv("MAAS_ASSET_STORAGE_DIR", dirA)
	t.Setenv("MAAS_ASSET_LOCAL_DIR", "")
	s1 := DefaultAssetStorage()
	s2 := DefaultAssetStorage()
	assert.Same(t, s1, s2, "DefaultAssetStorage should return cached instance when env is unchanged")

	dirB := t.TempDir()
	t.Setenv("MAAS_ASSET_STORAGE_DIR", dirB)
	s3, ok := DefaultAssetStorage().(*LocalPrivateAssetStorage)
	require.True(t, ok)
	assert.Equal(t, dirB, s3.baseDir)

	// 5. dialValidatedExternalIPs tries IPv4 fallback immediately when initial IPv6 fails with ENETUNREACH.
	var dialed []string
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	ips := []net.IPAddr{
		{IP: net.ParseIP("2606:4700:4700::1111")},
		{IP: net.ParseIP("2606:4700:4700::1001")},
		{IP: net.ParseIP("93.184.216.34")},
	}
	conn, err := dialValidatedExternalIPs(ctx, "tcp", "443", ips, func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		if strings.HasPrefix(addr, "[") {
			return nil, syscall.ENETUNREACH
		}
		return c1, nil
	})
	require.NoError(t, err)
	assert.Equal(t, c1, conn)
	assert.Equal(t, []string{"[2606:4700:4700::1111]:443", "93.184.216.34:443"}, dialed)

	// Blocked IP in resolved set still fails with ErrForbidden before dialing.
	_, err = dialValidatedExternalIPs(ctx, "tcp", "443", []net.IPAddr{
		{IP: net.ParseIP("93.184.216.34")},
		{IP: net.ParseIP("127.0.0.1")},
	}, func(_ context.Context, _, _ string) (net.Conn, error) {
		t.Fatal("must not dial when any resolved IP is blocked")
		return nil, nil
	})
	require.ErrorIs(t, err, ErrForbidden)
}

type readerWithClockAdvance struct {
	r       io.Reader
	advance func()
	done    bool
}

func (r *readerWithClockAdvance) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		r.advance()
	}
	return r.r.Read(p)
}

type postRenameHookStorage struct {
	*LocalPrivateAssetStorage
	afterRename func(srcKey, dstKey string)
	deletedKeys []string
	mu          sync.Mutex
}

func (s *postRenameHookStorage) Rename(ctx context.Context, srcKey, dstKey string) error {
	if err := s.LocalPrivateAssetStorage.Rename(ctx, srcKey, dstKey); err != nil {
		return err
	}
	if s.afterRename != nil {
		s.afterRename(srcKey, dstKey)
	}
	return nil
}

func (s *postRenameHookStorage) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	s.deletedKeys = append(s.deletedKeys, key)
	s.mu.Unlock()
	return s.LocalPrivateAssetStorage.Delete(ctx, key)
}

func (s *postRenameHookStorage) snapshotDeleted() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.deletedKeys))
	copy(out, s.deletedKeys)
	return out
}

func TestPutSignedUploadRefreshesClockAndProtectsWinnerObjectOnConflict(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))

	baseStorage, err := NewLocalPrivateAssetStorage(t.TempDir())
	require.NoError(t, err)
	hookStore := &postRenameHookStorage{LocalPrivateAssetStorage: baseStorage}

	curNow := time.Unix(1_760_000_000, 0).UTC()
	var clockMu sync.Mutex
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curNow = curNow.Add(d)
		clockMu.Unlock()
	}
	svc := NewAssetService(db, hookStore, nowFn)

	intent, err := svc.CreateUploadIntent(ctx, CreateUploadIntentInput{
		OrganizationID: 10,
		ProjectID:      20,
		OwnerUserID:    30,
		MimeType:       "image/png",
		TTL:            10 * time.Minute,
	})
	require.NoError(t, err)

	// PUT #1 spends 130s streaming staging bytes, completes its Rename to finalKey,
	// then stalls >120s before Phase 3 while PUT #2 reclaims the slot and commits DeliveryStateReady.
	winnerBytes := []byte("winner-ready-bytes")
	put1Reclaimed := false
	var finalKey string
	hookStore.afterRename = func(_, dst string) {
		if put1Reclaimed {
			return
		}
		put1Reclaimed = true
		finalKey = dst
		var row Asset
		require.NoError(t, db.First(&row, intent.Asset.ID).Error)
		// Phase 1 must have persisted the post-stream timestamp (+130s), not pre-stream t0.
		assert.Equal(t, nowFn().Unix(), row.UpdatedAt)

		advance(125 * time.Second)
		hookStore.afterRename = nil
		uploadedWinner, winErr := svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, bytes.NewReader(winnerBytes), "image/png")
		require.NoError(t, winErr)
		assert.Equal(t, DeliveryStateReady, uploadedWinner.DeliveryState)
	}

	slowBody := &readerWithClockAdvance{
		r:       bytes.NewReader([]byte("loser-stale-bytes")),
		advance: func() { advance(130 * time.Second) },
	}
	_, err = svc.PutSignedUpload(ctx, intent.Asset.PublicID, intent.UploadToken, slowBody, "image/png")
	require.ErrorIs(t, err, ErrConflict)

	assert.NotContains(t, hookStore.snapshotDeleted(), finalKey, "losing PUT must never delete the winner's finalKey")
	var persisted Asset
	require.NoError(t, db.First(&persisted, intent.Asset.ID).Error)
	assert.Equal(t, DeliveryStateReady, persisted.DeliveryState)
	rc, openErr := baseStorage.Open(ctx, persisted.StorageKey)
	require.NoError(t, openErr, "losing PUT must never delete the winner's ready object")
	defer rc.Close()
	got, readErr := io.ReadAll(rc)
	require.NoError(t, readErr)
	assert.Equal(t, winnerBytes, got)
}
