package integration

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"registry-backend/config"
	"registry-backend/drip"
	"registry-backend/ent/nodeversion"
	"registry-backend/ent/schema"
	"registry-backend/gateways/storage"
	handler "registry-backend/server/handlers"
	authorization "registry-backend/server/middleware/authorization"
	registry "registry-backend/services/registry"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestLocalNodeRestorePublication(t *testing.T) {
	ctx := context.Background()
	client, cleanup := setupDB(t, ctx)
	defer cleanup()
	const origin = "https://packages.example.test"
	base, err := config.ParseNodePackBaseURL(origin + "/artifacts")
	require.NoError(t, err)
	cfg := &config.Config{
		DripEnv: "selfhosted", CloudStorageBucketName: "packs", NodePackBaseURL: base,
		NodePackStorageDir: t.TempDir(), JWTSecret: strings.Repeat("test", 8),
	}
	files, err := storage.NewStorageService(cfg)
	require.NoError(t, err)
	impl := NewStrictServerImplementationWithMocks(client, cfg)
	svc := registry.NewRegistryService(files, impl.mockPubsubService, impl.mockSlackService, impl.mockDiscordService,
		impl.mockAlgolia, cfg, impl.NewRelicApp)
	impl.RegistryService = svc
	authz := authorization.NewAuthorizationManager(client, svc, impl.NewRelicApp).AuthorizationMiddleware()
	ctx, _ = setupTestUser(client)
	publisherID, err := setupPublisher(ctx, authz, impl)
	require.NoError(t, err)
	pat, err := setupPersonalAccessToken(ctx, authz, impl, publisherID)
	require.NoError(t, err)
	node, err := setupNode(ctx, authz, impl, publisherID)
	require.NoError(t, err)
	nodeID := *node.Id
	publish := withMiddleware(authz, impl.PublishNodeVersion)
	request := drip.PublishNodeVersionRequestObject{
		PublisherId: publisherID, NodeId: nodeID,
		Body: &drip.PublishNodeVersionJSONRequestBody{
			Node: *node, PersonalAccessToken: *pat,
			NodeVersion: drip.NodeVersion{Version: proto.String("1.0.0"), Dependencies: &[]string{}},
		},
	}
	initial, err := publish(ctx, request)
	require.NoError(t, err)
	originalVersion := initial.(drip.PublishNodeVersion201JSONResponse)

	// Before checksum sidecars and upload reservations, validated ZIPs could
	// be present on disk for versions left in the legacy pending state.
	path := filepath.Join(cfg.NodePackStorageDir, publisherID, nodeID, "1.0.0", "node.zip")
	archive := restoreTestZIP(t, publisherID, nodeID, "1.0.0")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0750))
	require.NoError(t, os.WriteFile(path, archive, 0600))
	require.NoError(t, client.NodeVersion.Update().Where(nodeversion.NodeIDEQ(nodeID)).
		SetStatusReason("").Exec(ctx))
	require.NoError(t, svc.UnlistSelfhostedNode(ctx, client, nodeID))

	artifacts := storage.LocalArtifactHandler(files,
		func(ctx context.Context, object string) error {
			return svc.CompleteLocalNodeUpload(ctx, client, object)
		},
		func(ctx context.Context, object string, deletedAt time.Time) error {
			return svc.CompleteLocalNodeRestore(ctx, client, object, deletedAt)
		},
		func(ctx context.Context, object string, deletedAt time.Time) error {
			return svc.AllowNewLocalRestoreZIP(ctx, client, object, deletedAt)
		})
	put := func(uploadURL string, payload []byte, expected int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, uploadURL, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/zip")
		rec := httptest.NewRecorder()
		artifacts.ServeHTTP(rec, req)
		require.Equal(t, expected, rec.Code, rec.Body.String())
		return rec
	}
	requireNodeStatus := func(want schema.NodeStatus) {
		t.Helper()
		current, err := client.Node.Get(ctx, nodeID)
		require.NoError(t, err)
		require.Equal(t, want, current.Status)
	}
	put(*originalVersion.SignedUrl, archive, http.StatusOK)
	requireNodeStatus(schema.NodeStatusDeleted)

	// Obtain the restore URL through the management form's authenticated API.
	admin, err := handler.NewSelfhostedAdminHandler("", "test-password", "", base, impl.DripStrictServerImplementation)
	require.NoError(t, err)
	login := httptest.NewRequest(http.MethodPost, handler.SelfhostedAdminPath+"/session", strings.NewReader(`{"accessKey":"test-password"}`))
	login.Header.Set("Origin", origin)
	login.Header.Set("Content-Type", "application/json")
	session := httptest.NewRecorder()
	admin.ServeHTTP(session, login)
	require.Equal(t, http.StatusOK, session.Code, session.Body.String())
	payload, err := json.Marshal(request.Body)
	require.NoError(t, err)
	reserve := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("%s/publishers/%s/nodes/%s/versions", handler.SelfhostedAdminPath, publisherID, nodeID), bytes.NewReader(payload))
	reserve.Header.Set("Origin", origin)
	reserve.Header.Set("Content-Type", "application/json")
	reserve.AddCookie(session.Result().Cookies()[0])
	reserved := httptest.NewRecorder()
	admin.ServeHTTP(reserved, reserve)
	require.Equal(t, http.StatusCreated, reserved.Code, reserved.Body.String())
	var restoration drip.PublishNodeVersion201JSONResponse
	require.NoError(t, json.Unmarshal(reserved.Body.Bytes(), &restoration))
	require.Equal(t, *originalVersion.NodeVersion.Id, *restoration.NodeVersion.Id)
	requireNodeStatus(schema.NodeStatusDeleted)

	require.NoError(t, os.Remove(path))
	missing := put(*restoration.SignedUrl, archive, http.StatusGone)
	require.Contains(t, missing.Body.String(), "original ZIP is unavailable")
	require.NoFileExists(t, path)
	requireNodeStatus(schema.NodeStatusDeleted)
	require.NoError(t, os.WriteFile(path, archive, 0600))

	put(*restoration.SignedUrl, append(bytes.Clone(archive), '\n'), http.StatusConflict)
	requireNodeStatus(schema.NodeStatusDeleted)
	completed := put(*restoration.SignedUrl, archive, http.StatusOK)
	digest := sha256.Sum256(archive)
	require.Equal(t, hex.EncodeToString(digest[:]), completed.Header().Get("X-Checksum-Sha256"))
	requireNodeStatus(schema.NodeStatusActive)
	put(*restoration.SignedUrl, archive, http.StatusOK)
	oldBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, archive, oldBytes)

	require.NoError(t, svc.UnlistSelfhostedNode(ctx, client, nodeID))
	put(*restoration.SignedUrl, archive, http.StatusGone)
	requireNodeStatus(schema.NodeStatusDeleted)

	// The publisher token path can reserve a new version after deletion.
	request.Body.NodeVersion.Version = proto.String("1.0.1")
	response, err := publish(ctx, request)
	require.NoError(t, err)
	next := response.(drip.PublishNodeVersion201JSONResponse)
	put(*next.SignedUrl, []byte("broken ZIP"), http.StatusBadRequest)
	requireNodeStatus(schema.NodeStatusDeleted)
	put(*next.SignedUrl, restoreTestZIP(t, publisherID, nodeID, "1.0.1"), http.StatusOK)
	requireNodeStatus(schema.NodeStatusActive)
	newPath := filepath.Join(cfg.NodePackStorageDir, publisherID, nodeID, "1.0.1", "node.zip")
	require.NoError(t, os.Remove(newPath))
	put(*next.SignedUrl, restoreTestZIP(t, publisherID, nodeID, "1.0.1"), http.StatusGone)
	require.NoFileExists(t, newPath)

	require.NoError(t, svc.UnlistSelfhostedVersion(ctx, client, nodeID, "1.0.1"))
	require.NoError(t, svc.UnlistSelfhostedNode(ctx, client, nodeID))
	response, err = publish(ctx, request)
	require.NoError(t, err)
	require.IsType(t, drip.PublishNodeVersion400JSONResponse{}, response)
	requireNodeStatus(schema.NodeStatusDeleted)

	require.NoError(t, client.Node.UpdateOneID(nodeID).SetStatus(schema.NodeStatusBanned).Exec(ctx))
	require.Error(t, svc.UnlistSelfhostedNode(ctx, client, nodeID))
	_, err = publish(ctx, request)
	require.Error(t, err)
	requireNodeStatus(schema.NodeStatusBanned)
}

func restoreTestZIP(t *testing.T, publisherID, nodeID, version string) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	entry, err := writer.Create("__init__.py")
	require.NoError(t, err)
	_, err = fmt.Fprintln(entry, "NODE_CLASS_MAPPINGS = {}")
	require.NoError(t, err)
	manifest, err := writer.Create("pyproject.toml")
	require.NoError(t, err)
	_, err = fmt.Fprintf(manifest, "[project]\nname = %q\nversion = %q\n[tool.comfy]\nPublisherId = %q\n", nodeID, version, publisherID)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return archive.Bytes()
}
