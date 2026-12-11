package integration

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"registry-backend/config"
	"registry-backend/drip"
	"registry-backend/ent"
	"registry-backend/ent/nodeversion"
	"registry-backend/ent/schema"
	"registry-backend/gateways/storage"
	handler "registry-backend/server/handlers"
	authorization "registry-backend/server/middleware/authorization"
	dripservices "registry-backend/services/registry"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestLocalNodeVersionPublication(t *testing.T) {
	client, cleanup := setupDB(t, context.Background())
	defer cleanup()

	base, err := config.ParseNodePackBaseURL("https://packages.example.test/artifacts")
	require.NoError(t, err)
	const bucket = "packs"
	cfg := &config.Config{
		DripEnv:                "selfhosted",
		CloudStorageBucketName: bucket,
		NodePackBaseURL:        base,
		NodePackStorageDir:     t.TempDir(),
		JWTSecret:              strings.Repeat("test", 8),
	}
	impl := NewStrictServerImplementationWithMocks(client, cfg)
	authz := authorization.NewAuthorizationManager(client, impl.RegistryService, impl.NewRelicApp).AuthorizationMiddleware()
	ctx, _ := setupTestUser(client)
	publisher, err := setupPublisher(ctx, authz, impl)
	require.NoError(t, err)
	pat, err := setupPersonalAccessToken(ctx, authz, impl, publisher)
	require.NoError(t, err)
	node, err := setupNode(ctx, authz, impl, publisher)
	require.NoError(t, err)

	const legacyVersion = "1.0.0+legacy.1"
	legacyObject := fmt.Sprintf("%s/%s/%s/node.zip", publisher, *node.Id, legacyVersion)
	legacyFile, err := client.StorageFile.Create().
		SetBucketName(bucket).
		SetFileType("zip").
		SetFilePath(legacyObject).
		SetFileURL(base.JoinPath(legacyObject).String()).
		Save(ctx)
	require.NoError(t, err)
	err = client.NodeVersion.Create().
		SetNodeID(*node.Id).
		SetVersion(legacyVersion).
		SetStatus(schema.NodeVersionStatusPending).
		SetPipDependencies([]string{}).
		SetStorageFile(legacyFile).
		Exec(ctx)
	require.NoError(t, err)

	object := fmt.Sprintf("%s/%s/2.0.0/node.zip", publisher, *node.Id)
	const signedURL = "https://packages.example.test/upload"
	impl.mockStorageService.On("GenerateSignedURL", bucket, object).Return(signedURL, nil)
	request := drip.PublishNodeVersionRequestObject{
		PublisherId: publisher,
		NodeId:      *node.Id,
		Body: &drip.PublishNodeVersionJSONRequestBody{
			PersonalAccessToken: *pat,
			Node:                *node,
			NodeVersion: drip.NodeVersion{
				Version:      proto.String("2.0.0"),
				Dependencies: &[]string{},
			},
		},
	}
	publish := withMiddleware(authz, impl.PublishNodeVersion)
	response, err := publish(ctx, request)
	require.NoError(t, err)
	reserved, ok := response.(drip.PublishNodeVersion201JSONResponse)
	require.True(t, ok, "%T", response)
	require.Equal(t, signedURL, *reserved.SignedUrl)
	require.Equal(t, drip.NodeVersionStatusPending, *reserved.NodeVersion.Status)

	response, err = publish(ctx, request)
	require.NoError(t, err)
	reissued, ok := response.(drip.PublishNodeVersion201JSONResponse)
	require.True(t, ok, "%T", response)
	require.Equal(t, *reserved.NodeVersion.Id, *reissued.NodeVersion.Id)

	pending, err := impl.InstallNode(ctx, drip.InstallNodeRequestObject{
		NodeId: *node.Id,
		Params: drip.InstallNodeParams{Version: proto.String("2.0.0")},
	})
	require.NoError(t, err)
	require.IsType(t, drip.InstallNode404JSONResponse{}, pending)

	assertCatalogLatest := func(version string) {
		t.Helper()
		catalog, err := impl.ListAllNodes(ctx, drip.ListAllNodesRequestObject{})
		require.NoError(t, err)
		list, ok := catalog.(drip.ListAllNodes200JSONResponse)
		require.True(t, ok, "%T", catalog)
		require.Len(t, *list.Nodes, 1)
		latest := (*list.Nodes)[0].LatestVersion
		require.NotNil(t, latest)
		require.Equal(t, version, *latest.Version)
		require.NotEmpty(t, *latest.DownloadUrl)
	}
	assertCatalogLatest(legacyVersion)

	searchByClass := func(id string) []drip.Node {
		t.Helper()
		result, err := impl.SearchNodes(ctx, drip.SearchNodesRequestObject{
			Params: drip.SearchNodesParams{Search: &id, IncludeBanned: proto.Bool(false)},
		})
		require.NoError(t, err)
		require.IsType(t, drip.SearchNodes200JSONResponse{}, result)
		return *result.(drip.SearchNodes200JSONResponse).Nodes
	}
	require.Empty(t, searchByClass("ExampleUpscale"))

	versions, err := impl.ListNodeVersions(ctx, drip.ListNodeVersionsRequestObject{NodeId: *node.Id})
	require.NoError(t, err)
	versionList, ok := versions.(drip.ListNodeVersions200JSONResponse)
	require.True(t, ok, "%T", versions)
	require.Len(t, versionList, 1)
	require.Equal(t, legacyVersion, *versionList[0].Version)

	nodesRequest := drip.ListComfyNodesRequestObject{NodeId: *node.Id, Version: "2.0.0"}
	pendingIndex, err := impl.ListComfyNodes(ctx, nodesRequest)
	require.NoError(t, err)
	require.IsType(t, drip.ListComfyNodes404JSONResponse{}, pendingIndex)

	const manifestJSON = `{
		"version": 1,
		"nodes": [{"id":"ExampleUpscale","name":"Example Upscale","schema":{
			"name":"ExampleUpscale","input":{"required":{"image":["IMAGE"]}},"output":["IMAGE"]
		}}]
	}`
	require.NoError(t, impl.RegistryService.CompleteLocalNodeUpload(ctx, client, object))
	require.NoError(t, impl.RegistryService.CompleteLocalNodeUpload(ctx, client, object))
	assertCatalogLatest("2.0.0")
	beforeProof, err := impl.ListComfyNodes(ctx, nodesRequest)
	require.NoError(t, err)
	require.Equal(t, drip.ListComfyNodes200JSONResponse{Nodes: []drip.VersionComfyNode{}}, beforeProof)
	require.Empty(t, searchByClass("ExampleUpscale"))

	files, err := storage.NewStorageService(cfg)
	require.NoError(t, err)
	impl.RegistryService = dripservices.NewRegistryService(files, impl.mockPubsubService, impl.mockSlackService,
		impl.mockDiscordService, impl.mockAlgolia, cfg, impl.NewRelicApp)
	storeArchive := func(object, version string) string {
		t.Helper()
		archive := restoreTestZIP(t, publisher, *node.Id, version)
		path := filepath.Join(cfg.NodePackStorageDir, filepath.FromSlash(object))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0750))
		require.NoError(t, os.WriteFile(path, archive, 0600))
		return fmt.Sprintf("%x", sha256.Sum256(archive))
	}
	const verifierKey = "test-only-verifier-key-32-bytes-long"
	admin, err := handler.NewSelfhostedAdminHandler("", "", verifierKey, base, impl.DripStrictServerImplementation)
	require.NoError(t, err)
	submit := func(version, body, signedBody, digest string) int {
		t.Helper()
		path := handler.SelfhostedAdminPath + "/nodes/" + *node.Id + "/versions/" + strings.ReplaceAll(version, "+", "%2B") + "/comfy-nodes"
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Node-Pack-SHA256", digest)
		if signedBody != "" {
			mac := hmac.New(sha256.New, []byte(verifierKey))
			fmt.Fprintf(mac, "registry-comfy-verification-v1\x00%s\x00%s\x00%s\x00%x", *node.Id, version, digest, sha256.Sum256([]byte(signedBody)))
			req.Header.Set("X-Node-Pack-Verification", fmt.Sprintf("%x", mac.Sum(nil)))
		}
		rec := httptest.NewRecorder()
		admin.ServeHTTP(rec, req)
		return rec.Code
	}
	digest := storeArchive(object, "2.0.0")
	require.Equal(t, http.StatusUnauthorized, submit("2.0.0", manifestJSON, "", digest))
	require.Equal(t, http.StatusUnauthorized, submit("2.0.0", manifestJSON, manifestJSON+" ", digest))
	require.Equal(t, http.StatusConflict, submit("2.0.0", manifestJSON, manifestJSON, strings.Repeat("0", 64)))
	require.Empty(t, searchByClass("ExampleUpscale"))
	require.Equal(t, http.StatusNoContent, submit("2.0.0", manifestJSON, manifestJSON, digest))
	require.Equal(t, http.StatusConflict, submit("2.0.0", manifestJSON, manifestJSON, digest))
	activeIndex, err := impl.ListComfyNodes(ctx, nodesRequest)
	require.NoError(t, err)
	index, ok := activeIndex.(drip.ListComfyNodes200JSONResponse)
	require.True(t, ok, "%T", activeIndex)
	require.True(t, index.Indexed)
	require.Len(t, index.Nodes, 1)
	require.Equal(t, "ExampleUpscale", index.Nodes[0].Id)
	require.NotNil(t, index.Nodes[0].Schema)
	require.Equal(t, []any{"IMAGE"}, (*index.Nodes[0].Schema)["output"])
	matches := searchByClass("exampleup")
	require.Len(t, matches, 1)
	require.Equal(t, *node.Id, *matches[0].Id)

	active, err := impl.InstallNode(ctx, drip.InstallNodeRequestObject{NodeId: *node.Id})
	require.NoError(t, err)
	version, ok := active.(drip.InstallNode200JSONResponse)
	require.True(t, ok, "%T", active)
	require.Equal(t, "2.0.0", *version.Version)
	require.Equal(t, drip.NodeVersionStatusActive, *version.Status)
	require.Equal(t, base.JoinPath(object).String(), *version.DownloadUrl)

	response, err = publish(ctx, request)
	require.NoError(t, err)
	require.IsType(t, drip.PublishNodeVersion400JSONResponse{}, response)

	require.True(t, ent.IsNotFound(impl.RegistryService.UnlistSelfhostedVersion(ctx, client, "unknown", "2.0.0")))
	require.NoError(t, impl.RegistryService.UnlistSelfhostedVersion(ctx, client, *node.Id, "2.0.0"))
	assertCatalogLatest(legacyVersion)
	require.Empty(t, searchByClass("ExampleUpscale"))
	removed, err := impl.InstallNode(ctx, drip.InstallNodeRequestObject{
		NodeId: *node.Id,
		Params: drip.InstallNodeParams{Version: proto.String("2.0.0")},
	})
	require.NoError(t, err)
	require.IsType(t, drip.InstallNode404JSONResponse{}, removed)

	err = client.NodeVersion.Update().Where(nodeversion.NodeIDEQ(*node.Id), nodeversion.VersionEQ(legacyVersion)).
		SetStatus(schema.NodeVersionStatusActive).Exec(ctx)
	require.NoError(t, err)
	const legacyManifest = `{"version":1,"nodes":[{"id":"LegacyNode"}]}`
	legacyDigest := storeArchive(legacyObject, legacyVersion)
	require.Equal(t, http.StatusNoContent, submit(legacyVersion, legacyManifest, legacyManifest, legacyDigest))
	backfilled, err := impl.ListComfyNodes(ctx, drip.ListComfyNodesRequestObject{NodeId: *node.Id, Version: legacyVersion})
	require.NoError(t, err)
	require.IsType(t, drip.ListComfyNodes200JSONResponse{}, backfilled)
	require.True(t, backfilled.(drip.ListComfyNodes200JSONResponse).Indexed)
	require.Equal(t, []drip.VersionComfyNode{{Id: "LegacyNode"}}, backfilled.(drip.ListComfyNodes200JSONResponse).Nodes)
	matches = searchByClass("LegacyNode")
	require.Len(t, matches, 1)
	require.Equal(t, *node.Id, *matches[0].Id)

	require.NoError(t, impl.RegistryService.UnlistSelfhostedNode(ctx, client, *node.Id))
	require.Empty(t, searchByClass("LegacyNode"))
	catalog, err := impl.ListAllNodes(ctx, drip.ListAllNodesRequestObject{
		Params: drip.ListAllNodesParams{IncludeBanned: proto.Bool(true)},
	})
	require.NoError(t, err)
	require.Empty(t, *catalog.(drip.ListAllNodes200JSONResponse).Nodes)
}
