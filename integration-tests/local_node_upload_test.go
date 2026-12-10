package integration

import (
	"context"
	"fmt"
	"registry-backend/config"
	"registry-backend/drip"
	"registry-backend/ent"
	"registry-backend/ent/schema"
	authorization "registry-backend/server/middleware/authorization"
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
	impl := NewStrictServerImplementationWithMocks(client, &config.Config{
		DripEnv:                "selfhosted",
		CloudStorageBucketName: bucket,
		NodePackBaseURL:        base,
		NodePackStorageDir:     t.TempDir(),
	})
	authz := authorization.NewAuthorizationManager(client, impl.RegistryService, impl.NewRelicApp).AuthorizationMiddleware()
	ctx, _ := setupTestUser(client)
	publisher, err := setupPublisher(ctx, authz, impl)
	require.NoError(t, err)
	pat, err := setupPersonalAccessToken(ctx, authz, impl, publisher)
	require.NoError(t, err)
	node, err := setupNode(ctx, authz, impl, publisher)
	require.NoError(t, err)

	legacyObject := fmt.Sprintf("%s/%s/1.0.0/node.zip", publisher, *node.Id)
	legacyFile, err := client.StorageFile.Create().
		SetBucketName(bucket).
		SetFileType("zip").
		SetFilePath(legacyObject).
		SetFileURL(base.JoinPath(legacyObject).String()).
		Save(ctx)
	require.NoError(t, err)
	err = client.NodeVersion.Create().
		SetNodeID(*node.Id).
		SetVersion("1.0.0").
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
	assertCatalogLatest("1.0.0")

	versions, err := impl.ListNodeVersions(ctx, drip.ListNodeVersionsRequestObject{NodeId: *node.Id})
	require.NoError(t, err)
	versionList, ok := versions.(drip.ListNodeVersions200JSONResponse)
	require.True(t, ok, "%T", versions)
	require.Len(t, versionList, 1)
	require.Equal(t, "1.0.0", *versionList[0].Version)

	require.NoError(t, impl.RegistryService.CompleteLocalNodeUpload(ctx, client, object))
	require.NoError(t, impl.RegistryService.CompleteLocalNodeUpload(ctx, client, object))
	assertCatalogLatest("2.0.0")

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
	assertCatalogLatest("1.0.0")
	removed, err := impl.InstallNode(ctx, drip.InstallNodeRequestObject{
		NodeId: *node.Id,
		Params: drip.InstallNodeParams{Version: proto.String("2.0.0")},
	})
	require.NoError(t, err)
	require.IsType(t, drip.InstallNode404JSONResponse{}, removed)

	require.NoError(t, impl.RegistryService.UnlistSelfhostedNode(ctx, client, *node.Id))
	catalog, err := impl.ListAllNodes(ctx, drip.ListAllNodesRequestObject{
		Params: drip.ListAllNodesParams{IncludeBanned: proto.Bool(true)},
	})
	require.NoError(t, err)
	require.Empty(t, *catalog.(drip.ListAllNodes200JSONResponse).Nodes)
}
