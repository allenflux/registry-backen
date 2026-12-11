package handler

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"registry-backend/ent"
	"registry-backend/gateways/storage"
	dripservices "registry-backend/services/registry"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
)

func (a *selfhostedAdmin) importComfyNodes(c echo.Context) error {
	if len(a.verifierKey) == 0 {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "Node runtime verification is disabled")
	}
	req := c.Request()
	sig, err := hex.DecodeString(req.Header.Get("X-Node-Pack-Verification"))
	if err != nil || len(sig) != sha256.Size {
		return echo.NewHTTPError(http.StatusUnauthorized, "A signed runtime verification is required")
	}
	digest := req.Header.Get("X-Node-Pack-SHA256")
	archiveHash, err := hex.DecodeString(digest)
	if err != nil || len(archiveHash) != sha256.Size || hex.EncodeToString(archiveHash) != digest {
		return echo.NewHTTPError(http.StatusBadRequest, "Expected a lowercase archive SHA-256")
	}
	contentType, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		return echo.NewHTTPError(http.StatusUnsupportedMediaType, "Use application/json")
	}
	controller := http.NewResponseController(c.Response())
	readDeadlineSet := controller.SetReadDeadline(time.Now().Add(15*time.Second)) == nil
	body := http.MaxBytesReader(c.Response(), req.Body, storage.MaxNodeManifestBytes)
	defer func() {
		_ = body.Close()
		if readDeadlineSet {
			_ = controller.SetReadDeadline(time.Time{})
		}
	}()
	raw, err := io.ReadAll(body)
	if err != nil {
		var readError net.Error
		if errors.As(err, &readError) && readError.Timeout() {
			return echo.NewHTTPError(http.StatusRequestTimeout, "Timed out reading the node manifest")
		}
		return echo.NewHTTPError(http.StatusBadRequest, "Could not read the node manifest within the size limit")
	}
	if readDeadlineSet {
		_ = controller.SetReadDeadline(time.Time{})
		readDeadlineSet = false
	}
	nodeID, version := c.Param("nodeId"), c.Param("version")
	if req.URL.RawPath != "" {
		var versionErr error
		nodeID, err = url.PathUnescape(nodeID)
		version, versionErr = url.PathUnescape(version)
		if err != nil || versionErr != nil {
			return echo.NewHTTPError(http.StatusBadRequest, "Invalid package or version encoding")
		}
	}
	if strings.ContainsAny(nodeID, "\x00/") || strings.ContainsAny(version, "\x00/") {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid package or version")
	}
	if !hmac.Equal(sig, runtimeManifestSignature(a.verifierKey, nodeID, version, digest, raw)) {
		return echo.NewHTTPError(http.StatusUnauthorized, "Invalid runtime verification signature")
	}
	manifest, err := storage.ParseNodeManifest(bytes.NewReader(raw))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}

	err = a.impl.RegistryService.StoreVerifiedNodeManifest(req.Context(), a.impl.Client, nodeID, version, digest, manifest)
	switch {
	case ent.IsNotFound(err), errors.Is(err, fs.ErrNotExist):
		return echo.NewHTTPError(http.StatusNotFound, "Active package version or archive not found")
	case errors.Is(err, dripservices.ErrComfyNodesAlreadyExist):
		return echo.NewHTTPError(http.StatusConflict, "This package version already has a verified node index")
	case errors.Is(err, storage.ErrNodeArchiveDigestMismatch):
		return echo.NewHTTPError(http.StatusConflict, "Verification SHA-256 does not match the published archive")
	case errors.Is(err, context.DeadlineExceeded):
		return echo.NewHTTPError(http.StatusGatewayTimeout, "Timed out checking the published archive")
	case err != nil:
		return echo.NewHTTPError(http.StatusInternalServerError, "Could not store the verified node index").SetInternal(err)
	default:
		return c.NoContent(http.StatusNoContent)
	}
}

func runtimeManifestSignature(key []byte, nodeID, version, digest string, manifest []byte) []byte {
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "registry-comfy-verification-v1\x00%s\x00%s\x00%s\x00%x", nodeID, version, digest, sha256.Sum256(manifest))
	return mac.Sum(nil)
}
