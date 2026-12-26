package maas

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
)

const (
	// AssetStorageBackendLocal identifies the private local filesystem storage backend.
	AssetStorageBackendLocal = "local"

	// DefaultMaxAssetBytes is the default maximum asset object size (25 MiB).
	DefaultMaxAssetBytes int64 = 25 * 1024 * 1024

	// Signed asset token scopes.
	AssetTokenScopeUpload           = "upload"
	AssetTokenScopeDownloadUser     = "download_user"
	AssetTokenScopeDownloadSupplier = "download_supplier"

	// Default signed token TTLs per scope.
	DefaultAssetUploadTokenTTL           = 10 * time.Minute
	DefaultAssetUserDownloadTokenTTL     = 5 * time.Minute
	DefaultAssetSupplierDownloadTokenTTL = 15 * time.Minute

	maxExternalAssetRedirects = 3
	externalAssetFetchTimeout = 30 * time.Second

	assetSigningSecretDomain = "maas:asset-token:v1:"
)

var (
	validAssetTokenScopes = []string{
		AssetTokenScopeUpload,
		AssetTokenScopeDownloadUser,
		AssetTokenScopeDownloadSupplier,
	}

	allowedAssetMimeTypes = map[string]struct{}{
		"image/png":                {},
		"image/jpeg":               {},
		"image/webp":               {},
		"image/gif":                {},
		"audio/mpeg":               {},
		"audio/wav":                {},
		"audio/ogg":                {},
		"audio/webm":               {},
		"audio/mp4":                {},
		"video/mp4":                {},
		"video/webm":               {},
		"application/octet-stream": {},
	}

	ephemeralAssetSecretOnce    sync.Once
	ephemeralAssetSecret        []byte
	assetSecretFallbackWarnOnce sync.Once
	assetTmpFallbackWarnOnce    sync.Once

	defaultAssetStorageMu    sync.Mutex
	defaultAssetStorageKey   string
	defaultAssetStorageCache *LocalPrivateAssetStorage

	blockedExternalIPPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("64:ff9b::/96"),
	}
)

func normalizeMimeType(raw string) string {
	v := strings.TrimSpace(raw)
	if before, _, ok := strings.Cut(v, ";"); ok {
		v = strings.TrimSpace(before)
	}
	return strings.ToLower(v)
}

func isAllowedAssetMimeType(mimeType string) bool {
	_, ok := allowedAssetMimeTypes[mimeType]
	return ok
}

// AssetStorage defines the private object storage contract for MaaS media assets.
type AssetStorage interface {
	BackendName() string
	Put(ctx context.Context, key string, r io.Reader, maxBytes int64) (size int64, sha256Hex string, err error)
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
}

// LocalPrivateAssetStorage persists private media assets on the local filesystem
// with strict path traversal protection and bounded streaming writes.
type LocalPrivateAssetStorage struct {
	baseDir string
}

func configuredAssetStorageDir() string {
	if dir := strings.TrimSpace(os.Getenv("MAAS_ASSET_STORAGE_DIR")); dir != "" {
		return dir
	}
	return strings.TrimSpace(os.Getenv("MAAS_ASSET_LOCAL_DIR"))
}

func defaultPersistentAssetStorageDir() string {
	return filepath.Join("data", "maas-assets")
}

// NewLocalPrivateAssetStorage creates a LocalPrivateAssetStorage rooted at baseDir.
// If baseDir is empty, it checks MAAS_ASSET_STORAGE_DIR, then MAAS_ASSET_LOCAL_DIR, then
// data/maas-assets (falling back to os.TempDir()/new-api-maas-assets only if data/maas-assets is unwritable).
func NewLocalPrivateAssetStorage(baseDir string) (*LocalPrivateAssetStorage, error) {
	dir := strings.TrimSpace(baseDir)
	explicit := dir != ""
	if !explicit {
		dir = configuredAssetStorageDir()
		explicit = dir != ""
	}
	if dir == "" {
		dir = defaultPersistentAssetStorageDir()
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve asset storage directory: %w", err)
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		if explicit {
			return nil, fmt.Errorf("create asset storage directory: %w", err)
		}
		fallbackDir := filepath.Join(os.TempDir(), "new-api-maas-assets")
		absFallback, absErr := filepath.Abs(fallbackDir)
		if absErr != nil {
			return nil, fmt.Errorf("create asset storage directory: %w", err)
		}
		if fbErr := os.MkdirAll(absFallback, 0o700); fbErr != nil {
			return nil, fmt.Errorf("create asset storage directory: %w", err)
		}
		assetTmpFallbackWarnOnce.Do(func() {
			common.SysError(common.LogText(
				"WARNING: default MaaS asset storage dir %s is unwritable (%v); falling back to temporary dir %s. Configure MAAS_ASSET_STORAGE_DIR for persistent storage.",
				absDir, err, absFallback,
			))
		})
		return &LocalPrivateAssetStorage{baseDir: absFallback}, nil
	}
	return &LocalPrivateAssetStorage{baseDir: absDir}, nil
}

// DefaultAssetStorage returns the default private LocalPrivateAssetStorage instance,
// caching the resolved storage while environment directories and working directory remain unchanged.
func DefaultAssetStorage() AssetStorage {
	wd, _ := os.Getwd()
	cacheKey := strings.TrimSpace(os.Getenv("MAAS_ASSET_STORAGE_DIR")) + "\x00" +
		strings.TrimSpace(os.Getenv("MAAS_ASSET_LOCAL_DIR")) + "\x00" + wd

	defaultAssetStorageMu.Lock()
	defer defaultAssetStorageMu.Unlock()
	if defaultAssetStorageCache != nil && defaultAssetStorageKey == cacheKey {
		return defaultAssetStorageCache
	}

	storage, err := NewLocalPrivateAssetStorage("")
	if err == nil {
		defaultAssetStorageKey = cacheKey
		defaultAssetStorageCache = storage
		return storage
	}

	fallbackDir := filepath.Join(os.TempDir(), "new-api-maas-assets")
	if absDir, absErr := filepath.Abs(fallbackDir); absErr == nil {
		fallbackDir = absDir
	}
	_ = os.MkdirAll(fallbackDir, 0o700)
	assetTmpFallbackWarnOnce.Do(func() {
		common.SysError(common.LogText(
			"WARNING: default MaaS asset storage dir is unwritable (%v); falling back to temporary dir %s. Configure MAAS_ASSET_STORAGE_DIR for persistent storage.",
			err, fallbackDir,
		))
	})
	fb := &LocalPrivateAssetStorage{baseDir: fallbackDir}
	defaultAssetStorageKey = cacheKey
	defaultAssetStorageCache = fb
	return fb
}

// BackendName returns the storage backend identifier.
func (s *LocalPrivateAssetStorage) BackendName() string {
	return AssetStorageBackendLocal
}

// normalizeRelKey validates key and returns a clean slash-separated relative path strictly inside s.baseDir.
func (s *LocalPrivateAssetStorage) normalizeRelKey(key string) (string, error) {
	if s == nil || strings.TrimSpace(s.baseDir) == "" {
		return "", ErrMaaSUnavailable
	}
	if key == "" || strings.ContainsRune(key, '\x00') || strings.ContainsRune(key, '\\') {
		return "", fmt.Errorf("%w: invalid asset storage key", ErrInvalidInput)
	}
	if strings.HasPrefix(key, "/") {
		return "", fmt.Errorf("%w: invalid asset storage key", ErrInvalidInput)
	}
	for segment := range strings.SplitSeq(key, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("%w: invalid asset storage key", ErrInvalidInput)
		}
		for i := range len(segment) {
			if segment[i] < 0x20 || segment[i] == 0x7f {
				return "", fmt.Errorf("%w: invalid asset storage key", ErrInvalidInput)
			}
		}
	}
	cleanSlash := path.Clean(key)
	if cleanSlash == "." || cleanSlash == ".." || strings.HasPrefix(cleanSlash, "../") || strings.HasPrefix(cleanSlash, "/") {
		return "", fmt.Errorf("%w: invalid asset storage key", ErrInvalidInput)
	}
	return cleanSlash, nil
}

func wrapAssetRootErr(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrInvalid) || strings.Contains(err.Error(), "escapes from parent") {
		return fmt.Errorf("%w: %s: %v", ErrInvalidInput, op, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// Put streams r to key with a strict upper bound of maxBytes, returning the written byte count and SHA-256 hex digest.
func (s *LocalPrivateAssetStorage) Put(ctx context.Context, key string, r io.Reader, maxBytes int64) (int64, string, error) {
	if ctx != nil && ctx.Err() != nil {
		return 0, "", ctx.Err()
	}
	if r == nil {
		return 0, "", fmt.Errorf("%w: asset body is required", ErrInvalidInput)
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxAssetBytes
	}
	relPath, err := s.normalizeRelKey(key)
	if err != nil {
		return 0, "", err
	}
	absBase, err := filepath.Abs(s.baseDir)
	if err != nil {
		return 0, "", fmt.Errorf("resolve asset base dir: %w", err)
	}
	if err := os.MkdirAll(absBase, 0o700); err != nil {
		return 0, "", fmt.Errorf("create asset base directory: %w", err)
	}
	root, err := os.OpenRoot(absBase)
	if err != nil {
		return 0, "", fmt.Errorf("open asset storage root: %w", err)
	}
	defer root.Close()

	parentRel := path.Dir(relPath)
	if parentRel != "." {
		if err := root.MkdirAll(parentRel, 0o700); err != nil {
			return 0, "", wrapAssetRootErr("create asset parent directory", err)
		}
	}
	if info, statErr := root.Lstat(relPath); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return 0, "", fmt.Errorf("%w: symlink asset target is not permitted", ErrInvalidInput)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return 0, "", wrapAssetRootErr("stat asset target", statErr)
	}

	var randBuf [12]byte
	if _, err := rand.Read(randBuf[:]); err != nil {
		return 0, "", fmt.Errorf("generate temporary asset name: %w", err)
	}
	tmpName := ".asset-upload-" + hex.EncodeToString(randBuf[:])
	tmpRel := tmpName
	if parentRel != "." {
		tmpRel = path.Join(parentRel, tmpName)
	}
	tmpFile, err := root.OpenFile(tmpRel, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, "", wrapAssetRootErr("create temporary asset file", err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = root.Remove(tmpRel)
		}
	}()

	hasher := sha256.New()
	limited := io.LimitReader(r, maxBytes+1)
	written, copyErr := io.Copy(io.MultiWriter(tmpFile, hasher), limited)
	closeErr := tmpFile.Close()
	if copyErr != nil {
		return 0, "", fmt.Errorf("write asset content: %w", copyErr)
	}
	if closeErr != nil {
		return 0, "", fmt.Errorf("close temporary asset file: %w", closeErr)
	}
	if ctx != nil && ctx.Err() != nil {
		return 0, "", ctx.Err()
	}
	if written > maxBytes {
		return 0, "", fmt.Errorf("%w: asset exceeds maximum allowed size of %d bytes", ErrInvalidInput, maxBytes)
	}
	if err := root.Chmod(tmpRel, 0o600); err != nil {
		return 0, "", wrapAssetRootErr("chmod asset file", err)
	}
	if err := root.Rename(tmpRel, relPath); err != nil {
		return 0, "", wrapAssetRootErr("commit asset file", err)
	}
	cleanupTmp = false
	return written, hex.EncodeToString(hasher.Sum(nil)), nil
}

// Open opens a stored asset for reading, strictly confined to s.baseDir via os.OpenRoot.
func (s *LocalPrivateAssetStorage) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	relPath, err := s.normalizeRelKey(key)
	if err != nil {
		return nil, err
	}
	absBase, err := filepath.Abs(s.baseDir)
	if err != nil {
		return nil, fmt.Errorf("resolve asset base dir: %w", err)
	}
	root, err := os.OpenRoot(absBase)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("open asset storage root: %w", err)
	}
	defer root.Close()

	info, err := root.Lstat(relPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, wrapAssetRootErr("stat asset file", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: symlink asset is not permitted", ErrInvalidInput)
	}
	if info.IsDir() {
		return nil, ErrNotFound
	}
	f, err := root.Open(relPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, wrapAssetRootErr("open asset file", err)
	}
	if fInfo, statErr := f.Stat(); statErr != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat open asset file: %w", statErr)
	} else if fInfo.IsDir() {
		_ = f.Close()
		return nil, ErrNotFound
	}
	return f, nil
}

// Delete removes a stored asset idempotently within s.baseDir (missing files do not return an error),
// and cleans up any orphaned upload staging siblings (key+".staging" and key+".tmp.*").
func (s *LocalPrivateAssetStorage) Delete(ctx context.Context, key string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	relPath, err := s.normalizeRelKey(key)
	if err != nil {
		return err
	}
	absBase, err := filepath.Abs(s.baseDir)
	if err != nil {
		return fmt.Errorf("resolve asset base dir: %w", err)
	}
	root, err := os.OpenRoot(absBase)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open asset storage root: %w", err)
	}
	defer root.Close()

	if err := root.Remove(relPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return wrapAssetRootErr("delete asset file", err)
	}
	if err := removeSiblingPrefixesInRoot(root, path.Dir(relPath), path.Base(relPath)+".tmp.", path.Base(relPath)+".staging"); err != nil {
		return err
	}
	return nil
}

// DeletePrefix removes all non-directory files within s.baseDir sharing the given slash-separated key prefix.
func (s *LocalPrivateAssetStorage) DeletePrefix(ctx context.Context, prefix string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	relPrefix, err := s.normalizeRelKey(prefix)
	if err != nil {
		return err
	}
	absBase, err := filepath.Abs(s.baseDir)
	if err != nil {
		return fmt.Errorf("resolve asset base dir: %w", err)
	}
	root, err := os.OpenRoot(absBase)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open asset storage root: %w", err)
	}
	defer root.Close()

	return removeSiblingPrefixesInRoot(root, path.Dir(relPrefix), path.Base(relPrefix), "")
}

func removeSiblingPrefixesInRoot(root *os.Root, parentRel, namePrefix, exactName string) error {
	dirFile, err := root.Open(parentRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return wrapAssetRootErr("open asset parent directory", err)
	}
	entries, readErr := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read asset parent directory: %w", readErr)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if (namePrefix != "" && strings.HasPrefix(name, namePrefix)) || (exactName != "" && name == exactName) {
			siblingRel := name
			if parentRel != "." {
				siblingRel = path.Join(parentRel, name)
			}
			if rmErr := root.Remove(siblingRel); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return wrapAssetRootErr("delete temporary asset file", rmErr)
			}
		}
	}
	return nil
}

// Rename atomically moves a stored object from srcKey to dstKey strictly within s.baseDir.
func (s *LocalPrivateAssetStorage) Rename(ctx context.Context, srcKey, dstKey string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	srcRel, err := s.normalizeRelKey(srcKey)
	if err != nil {
		return err
	}
	dstRel, err := s.normalizeRelKey(dstKey)
	if err != nil {
		return err
	}
	absBase, err := filepath.Abs(s.baseDir)
	if err != nil {
		return fmt.Errorf("resolve asset base dir: %w", err)
	}
	root, err := os.OpenRoot(absBase)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return fmt.Errorf("open asset storage root: %w", err)
	}
	defer root.Close()

	srcInfo, err := root.Lstat(srcRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return wrapAssetRootErr("stat source asset file", err)
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: symlink source asset is not permitted", ErrInvalidInput)
	}
	if dstParent := path.Dir(dstRel); dstParent != "." {
		if err := root.MkdirAll(dstParent, 0o700); err != nil {
			return wrapAssetRootErr("create asset parent directory", err)
		}
	}
	if dstInfo, statErr := root.Lstat(dstRel); statErr == nil {
		if dstInfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink destination asset is not permitted", ErrInvalidInput)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return wrapAssetRootErr("stat destination asset file", statErr)
	}
	if err := root.Rename(srcRel, dstRel); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return wrapAssetRootErr("rename asset file", err)
	}
	return nil
}

// AssetTokenClaims holds the verified payload of a signed short-TTL asset token.
type AssetTokenClaims struct {
	AssetPublicID string `json:"aid"`
	Scope         string `json:"scp"`
	ExpiresAt     int64  `json:"exp"`
	IssuedAt      int64  `json:"iat"`
}

func resolveAssetSigningSecret(override []byte) []byte {
	var raw []byte
	switch {
	case len(override) > 0:
		raw = override
	case strings.TrimSpace(os.Getenv("MAAS_ASSET_SIGNING_SECRET")) != "":
		raw = []byte(strings.TrimSpace(os.Getenv("MAAS_ASSET_SIGNING_SECRET")))
	case strings.TrimSpace(os.Getenv("CRYPTO_SECRET")) != "":
		raw = []byte(strings.TrimSpace(os.Getenv("CRYPTO_SECRET")))
	case strings.TrimSpace(common.CryptoSecret) != "":
		raw = []byte(strings.TrimSpace(common.CryptoSecret))
	case strings.TrimSpace(os.Getenv("SESSION_SECRET")) != "":
		raw = []byte(strings.TrimSpace(os.Getenv("SESSION_SECRET")))
	case strings.TrimSpace(common.SessionSecret) != "":
		raw = []byte(strings.TrimSpace(common.SessionSecret))
	default:
		assetSecretFallbackWarnOnce.Do(func() {
			common.SysError(common.LogText(
				"WARNING: MAAS_ASSET_SIGNING_SECRET, CRYPTO_SECRET, and SESSION_SECRET are unset; using process-local asset signing secret. Multi-replica deployments and restarts require configuring MAAS_ASSET_SIGNING_SECRET, CRYPTO_SECRET, or SESSION_SECRET.",
			))
		})
		ephemeralAssetSecretOnce.Do(func() {
			buf := make([]byte, 32)
			if _, err := rand.Read(buf); err != nil {
				panic("failed to generate ephemeral maas asset signing secret: " + err.Error())
			}
			ephemeralAssetSecret = buf
		})
		raw = ephemeralAssetSecret
	}
	h := sha256.New()
	_, _ = h.Write([]byte(assetSigningSecretDomain))
	_, _ = h.Write(raw)
	return h.Sum(nil)
}

// DefaultAssetTokenTTL returns the default TTL for a given asset token scope.
func DefaultAssetTokenTTL(scope string) (time.Duration, error) {
	switch scope {
	case AssetTokenScopeUpload:
		return DefaultAssetUploadTokenTTL, nil
	case AssetTokenScopeDownloadUser:
		return DefaultAssetUserDownloadTokenTTL, nil
	case AssetTokenScopeDownloadSupplier:
		return DefaultAssetSupplierDownloadTokenTTL, nil
	default:
		return 0, fmt.Errorf("%w: unsupported asset token scope %q", ErrInvalidInput, scope)
	}
}

// SignAssetToken generates an HMAC-SHA256 signed short-TTL token scoped to assetPublicID and scope.
// If secret is empty, the configured MAAS_ASSET_SIGNING_SECRET (or ephemeral fallback) is used.
func SignAssetToken(assetPublicID, scope string, issuedAt, expiresAt int64, secret []byte) (string, error) {
	if strings.TrimSpace(assetPublicID) == "" {
		return "", fmt.Errorf("%w: asset_public_id is required", ErrInvalidInput)
	}
	if !slices.Contains(validAssetTokenScopes, scope) {
		return "", fmt.Errorf("%w: invalid asset token scope", ErrInvalidInput)
	}
	if expiresAt <= issuedAt {
		return "", fmt.Errorf("%w: token expiry must be after issued_at", ErrInvalidInput)
	}
	payload, err := common.Marshal(AssetTokenClaims{
		AssetPublicID: assetPublicID,
		Scope:         scope,
		ExpiresAt:     expiresAt,
		IssuedAt:      issuedAt,
	})
	if err != nil {
		return "", fmt.Errorf("marshal asset token claims: %w", err)
	}
	encodedPayload := base64.RawURLEncoding.EncodeToString(payload)
	key := resolveAssetSigningSecret(secret)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(encodedPayload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encodedPayload + "." + sig, nil
}

// VerifyAssetToken verifies an HMAC-SHA256 asset token against expectedAssetPublicID, expectedScope, and now (Unix seconds).
// If expectedScope is empty, any valid scope in validAssetTokenScopes is accepted and returned in claims.Scope.
func VerifyAssetToken(token, expectedAssetPublicID, expectedScope string, now int64, secret []byte) (*AssetTokenClaims, error) {
	encodedPayload, encodedSig, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || encodedPayload == "" || encodedSig == "" || strings.ContainsRune(encodedSig, '.') {
		return nil, fmt.Errorf("%w: malformed asset token", ErrUnauthorized)
	}
	sig, err := base64.RawURLEncoding.DecodeString(encodedSig)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid asset token signature encoding", ErrUnauthorized)
	}
	key := resolveAssetSigningSecret(secret)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(encodedPayload))
	expectedSig := mac.Sum(nil)
	if !hmac.Equal(sig, expectedSig) {
		return nil, fmt.Errorf("%w: invalid asset token signature", ErrUnauthorized)
	}
	rawPayload, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid asset token payload", ErrUnauthorized)
	}
	var claims AssetTokenClaims
	if err := common.Unmarshal(rawPayload, &claims); err != nil {
		return nil, fmt.Errorf("%w: corrupt asset token payload", ErrUnauthorized)
	}
	if claims.AssetPublicID == "" || claims.AssetPublicID != expectedAssetPublicID {
		return nil, fmt.Errorf("%w: asset token subject mismatch", ErrUnauthorized)
	}
	if !slices.Contains(validAssetTokenScopes, claims.Scope) {
		return nil, fmt.Errorf("%w: invalid asset token scope", ErrUnauthorized)
	}
	if expectedScope != "" && claims.Scope != expectedScope {
		return nil, fmt.Errorf("%w: asset token scope mismatch", ErrUnauthorized)
	}
	if now >= claims.ExpiresAt {
		return nil, fmt.Errorf("%w: asset token expired", ErrUnauthorized)
	}
	return &claims, nil
}

// TransferExternalURLResult holds metadata from a bounded external URL transfer.
type TransferExternalURLResult struct {
	SizeBytes int64
	SHA256    string
	MimeType  string
}

func isExternalAssetFetchEnabled() bool {
	raw := strings.TrimSpace(os.Getenv("MAAS_ALLOW_EXTERNAL_ASSET_FETCH"))
	if raw == "" {
		return true
	}
	return !strings.EqualFold(raw, "false") && raw != "0"
}

func validateExternalAssetURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid external asset URL", ErrInvalidInput)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: external asset URL must use http or https", ErrInvalidInput)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("%w: external asset URL missing host", ErrInvalidInput)
	}
	return u, nil
}

func isBlockedExternalIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() {
		return true
	}
	for _, prefix := range blockedExternalIPPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// dialValidatedExternalIPs validates every resolved IP against SSRF blocks and dials them in
// dual-stack order (falling back to IPv4 immediately if an initial IPv6 dial fails, e.g. ENETUNREACH).
func dialValidatedExternalIPs(
	dialCtx context.Context,
	network, port string,
	ips []net.IPAddr,
	dialFn func(ctx context.Context, network, addr string) (net.Conn, error),
) (net.Conn, error) {
	if len(ips) == 0 {
		return nil, fmt.Errorf("%w: external asset host resolved to no addresses", ErrInvalidInput)
	}
	for _, ipAddr := range ips {
		if isBlockedExternalIP(ipAddr.IP) {
			return nil, fmt.Errorf("%w: external asset host resolves to blocked IP", ErrForbidden)
		}
	}

	ordered := make([]net.IPAddr, 0, len(ips))
	ordered = append(ordered, ips[0])
	if ips[0].IP.To4() == nil {
		for _, ipAddr := range ips[1:] {
			if ipAddr.IP.To4() != nil {
				ordered = append(ordered, ipAddr)
			}
		}
		for _, ipAddr := range ips[1:] {
			if ipAddr.IP.To4() == nil {
				ordered = append(ordered, ipAddr)
			}
		}
	} else {
		ordered = append(ordered, ips[1:]...)
	}

	var lastErr error
	for _, ipAddr := range ordered {
		if dialCtx != nil && dialCtx.Err() != nil {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, dialCtx.Err()
		}
		conn, err := dialFn(dialCtx, network, net.JoinHostPort(ipAddr.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// TransferExternalURL downloads an external http/https asset into storage under storageKey.
// Enabled by default unless MAAS_ALLOW_EXTERNAL_ASSET_FETCH=false (or 0).
// Enforces http/https, blocks loopback/private/link-local IPs (including on redirects),
// allows at most 3 redirects, and bounds the stream to maxBytes (default 25 MiB).
func TransferExternalURL(ctx context.Context, storage AssetStorage, storageKey, rawURL string, maxBytes int64) (*TransferExternalURLResult, error) {
	if !isExternalAssetFetchEnabled() {
		return nil, fmt.Errorf("%w: external asset fetch is disabled", ErrForbidden)
	}
	if storage == nil {
		return nil, ErrMaaSUnavailable
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxAssetBytes
	}
	if maxBytes > DefaultMaxAssetBytes {
		maxBytes = DefaultMaxAssetBytes
	}
	parsedURL, err := validateExternalAssetURL(rawURL)
	if err != nil {
		return nil, err
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid target address", ErrInvalidInput)
			}
			ips, err := net.DefaultResolver.LookupIPAddr(dialCtx, host)
			if err != nil {
				return nil, fmt.Errorf("resolve external asset host: %w", err)
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("%w: external asset host resolved to no addresses", ErrInvalidInput)
			}
			return dialValidatedExternalIPs(dialCtx, network, port, ips, dialer.DialContext)
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		Timeout:   externalAssetFetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxExternalAssetRedirects {
				return fmt.Errorf("%w: external asset URL exceeded max redirects (%d)", ErrInvalidInput, maxExternalAssetRedirects)
			}
			if _, err := validateExternalAssetURL(req.URL.String()); err != nil {
				return err
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build external asset request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, fmt.Errorf("%w: external asset fetch returned status %d", ErrMaaSUnavailable, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: external asset fetch returned status %d", ErrInvalidInput, resp.StatusCode)
	}
	if resp.ContentLength == 0 {
		return nil, fmt.Errorf("%w: external asset must not be empty", ErrInvalidInput)
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("%w: external asset exceeds maximum allowed size of %d bytes", ErrInvalidInput, maxBytes)
	}

	mimeType := normalizeMimeType(resp.Header.Get("Content-Type"))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	if !isAllowedAssetMimeType(mimeType) {
		return nil, fmt.Errorf("%w: unsupported external asset mime_type %q", ErrInvalidInput, mimeType)
	}

	size, digest, err := storage.Put(ctx, storageKey, resp.Body, maxBytes)
	if err != nil {
		return nil, err
	}
	if size <= 0 {
		delParent := ctx
		if delParent == nil {
			delParent = context.Background()
		}
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(delParent), 5*time.Second)
		defer cancel()
		_ = storage.Delete(delCtx, storageKey)
		return nil, fmt.Errorf("%w: external asset must not be empty", ErrInvalidInput)
	}
	return &TransferExternalURLResult{
		SizeBytes: size,
		SHA256:    digest,
		MimeType:  mimeType,
	}, nil
}
