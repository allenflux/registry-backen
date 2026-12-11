package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"registry-backend/config"
	"registry-backend/drip"
	"registry-backend/ent"
	"registry-backend/ent/schema"
	"registry-backend/server/middleware/authentication"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestResolveComfyNodePublicLookup(t *testing.T) {
	ctx := context.Background()
	client, cleanup := setupDB(t, ctx)
	defer cleanup()

	const bucket = "resolver-test-bucket"
	const classType = " Example+节点 [A]# "
	origin, err := url.Parse("https://example.org/artifacts")
	require.NoError(t, err)
	impl := NewStrictServerImplementationWithMocks(client, &config.Config{
		DripEnv:                "selfhosted",
		CloudStorageBucketName: bucket,
		NodePackBaseURL:        origin,
		NodePackStorageDir:     t.TempDir(),
	})
	e := echo.New()
	e.Use(authentication.FirebaseAuthMiddleware(client))
	e.Use(authentication.ServiceAccountAuthMiddleware())
	drip.RegisterHandlers(e, drip.NewStrictHandler(impl, nil))

	publisher, err := client.Publisher.Create().SetID("resolver-publisher").SetName("Publisher").Save(ctx)
	require.NoError(t, err)
	pack := func(id, name string, status schema.NodeStatus) *ent.Node {
		t.Helper()
		record, err := client.Node.Create().SetID(id).SetNormalizedID(id).SetPublisherID(publisher.ID).
			SetName(name).SetStatus(status).SetTotalInstall(3).SetLicense("MIT").
			SetRepositoryURL("https://example.org/" + id).Save(ctx)
		require.NoError(t, err)
		return record
	}
	release := func(pkg *ent.Node, version, id, artifactBucket string, status schema.NodeVersionStatus, indexed schema.ComfyNodeExtractStatus) {
		t.Helper()
		create := client.NodeVersion.Create().SetNodeID(pkg.ID).SetVersion(version).
			SetPipDependencies([]string{}).SetStatus(status).SetComfyNodeExtractStatus(indexed)
		if artifactBucket != "" {
			path := publisher.ID + "/" + pkg.ID + "/" + version + "/node.zip"
			file, err := client.StorageFile.Create().SetBucketName(artifactBucket).
				SetFilePath(path).SetFileURL(origin.JoinPath(path).String()).SetFileType("zip").Save(ctx)
			require.NoError(t, err)
			create.SetStorageFile(file)
		}
		record, err := create.Save(ctx)
		require.NoError(t, err)
		require.NoError(t, client.ComfyNode.Create().SetNodeVersionID(record.ID).SetName(id).Exec(ctx))
	}
	pkgA := pack("example-a", "Example A", schema.NodeStatusActive)
	pkgB := pack("example-b", "Example B", schema.NodeStatusActive)
	hidden := pack("example-deleted", "Hidden", schema.NodeStatusDeleted)
	const active = schema.NodeVersionStatusActive
	const indexed = schema.ComfyNodeExtractStatusVerified
	release(pkgA, "1.10.0", classType, bucket, active, indexed)
	release(pkgA, "1.9.0", classType, bucket, active, indexed)
	release(pkgA, "2.0.0", classType, bucket, active, schema.ComfyNodeExtractStatusPending)
	release(pkgA, "3.0.0", classType, bucket, schema.NodeVersionStatusDeleted, indexed)
	release(pkgA, "4.0.0", classType, "", active, indexed)
	release(pkgA, "5.0.0", classType, "different-bucket", active, indexed)
	release(pkgA, "6.0.0", "AnotherClass", bucket, active, indexed)
	release(pkgB, "2.0.0", classType, bucket, active, indexed)
	release(hidden, "2.0.0", classType, bucket, active, indexed)

	get := func(query url.Values) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/comfy-nodes/resolve?"+query.Encode(), nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	response := get(url.Values{"class_type": {classType}})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var result drip.ResolveComfyNodeResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.Equal(t, []drip.ComfyNodePackageCandidate{
		{NodeId: pkgA.ID, Name: proto.String(pkgA.Name), Version: "1.10.0"},
		{NodeId: pkgB.ID, Name: proto.String(pkgB.Name), Version: "2.0.0"},
	}, result.Candidates)

	for _, nonMatch := range []string{strings.ToLower(classType), strings.TrimSpace(classType), "Example"} {
		response = get(url.Values{"class_type": {nonMatch}})
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		require.JSONEq(t, `{"candidates":[]}`, response.Body.String())
	}
	require.Equal(t, http.StatusBadRequest, get(nil).Code)
	for _, invalid := range []string{"", " \t ", "\x00", "\xff", strings.Repeat("类", 86)} {
		require.Equal(t, http.StatusBadRequest, get(url.Values{"class_type": {invalid}}).Code)
	}

	for _, pkg := range []*ent.Node{pkgA, pkgB} {
		record, err := client.Node.Get(ctx, pkg.ID)
		require.NoError(t, err)
		require.EqualValues(t, 3, record.TotalInstall)
	}
}
