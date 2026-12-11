package integration

import (
	"context"
	"encoding/json"
	"registry-backend/config"
	"registry-backend/drip"
	"registry-backend/ent/schema"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestListPublicSelfhostedComfyNodes(t *testing.T) {
	ctx := context.Background()
	client, cleanup := setupDB(t, ctx)
	defer cleanup()

	impl := NewStrictServerImplementationWithMocks(client, &config.Config{
		DripEnv:            "selfhosted",
		NodePackStorageDir: t.TempDir(),
	})
	publisher, err := client.Publisher.Create().SetID("comfy-read-publisher").SetName("Reader").Save(ctx)
	require.NoError(t, err)
	node, err := client.Node.Create().SetID("comfy-read-pack").SetNormalizedID("comfy-read-pack").
		SetPublisherID(publisher.ID).SetName("Read test").SetLicense("MIT").
		SetRepositoryURL("https://example.org/comfy-read-pack").Save(ctx)
	require.NoError(t, err)

	active, err := client.NodeVersion.Create().SetNodeID(node.ID).SetVersion("1.0.0").
		SetPipDependencies([]string{}).SetStatus(schema.NodeVersionStatusActive).
		SetComfyNodeExtractStatus(schema.ComfyNodeExtractStatusVerified).Save(ctx)
	require.NoError(t, err)
	const maxSeed = json.Number("18446744073709551615")
	_, err = client.ComfyNode.CreateBulk(
		client.ComfyNode.Create().SetNodeVersionID(active.ID).SetName("ModernNode").
			SetDisplayName("Modern display").SetObjectInfo(map[string]any{
			"display_name": "Alternate display", "category": "image", "output": []any{"IMAGE"},
			"input": map[string]any{"required": map[string]any{"seed": []any{"INT", map[string]any{"max": maxSeed}}}},
		}),
		client.ComfyNode.Create().SetNodeVersionID(active.ID).SetName("LegacyNode").
			SetCategory("testing").SetInputTypes(`{"required":{"value":"INT"}}`),
		client.ComfyNode.Create().SetNodeVersionID(active.ID).SetName("IDOnlyNode"),
	).Save(ctx)
	require.NoError(t, err)

	unindexed, err := client.NodeVersion.Create().SetNodeID(node.ID).SetVersion("1.1.0").
		SetPipDependencies([]string{}).SetStatus(schema.NodeVersionStatusActive).
		SetComfyNodeExtractStatus(schema.ComfyNodeExtractStatusSuccess).Save(ctx)
	require.NoError(t, err)
	require.NoError(t, client.ComfyNode.Create().SetNodeVersionID(unindexed.ID).SetName("UnavailableNode").Exec(ctx))

	list := func(version string) drip.ListComfyNodesResponseObject {
		t.Helper()
		response, err := impl.ListComfyNodes(ctx, drip.ListComfyNodesRequestObject{
			NodeId: node.ID, Version: version,
		})
		require.NoError(t, err)
		return response
	}
	get := func(version string) drip.GetComfyNodeResponseObject {
		t.Helper()
		response, err := impl.GetComfyNode(ctx, drip.GetComfyNodeRequestObject{
			NodeId: node.ID, Version: version, ComfyNodeId: "ModernNode",
		})
		require.NoError(t, err)
		return response
	}

	listed, ok := list(active.Version).(drip.ListComfyNodes200JSONResponse)
	require.True(t, ok)
	require.True(t, listed.Indexed)
	require.Len(t, listed.Nodes, 3)
	require.Equal(t, drip.VersionComfyNode{Id: "IDOnlyNode"}, listed.Nodes[0])
	require.Equal(t, "LegacyNode", listed.Nodes[1].Id)
	require.Equal(t, "testing", *listed.Nodes[1].Category)
	require.Equal(t, map[string]any{"required": map[string]any{"value": "INT"}}, (*listed.Nodes[1].Schema)["input"])
	require.Equal(t, "ModernNode", listed.Nodes[2].Id)
	require.Equal(t, "Modern display", *listed.Nodes[2].Name)
	require.Equal(t, "image", *listed.Nodes[2].Category)
	require.Equal(t, []any{"IMAGE"}, (*listed.Nodes[2].Schema)["output"])
	require.Equal(t, map[string]any{"required": map[string]any{"seed": []any{"INT", map[string]any{"max": maxSeed}}}}, (*listed.Nodes[2].Schema)["input"])
	require.IsType(t, drip.GetComfyNode200JSONResponse{}, get(active.Version))

	listed, ok = list(unindexed.Version).(drip.ListComfyNodes200JSONResponse)
	require.True(t, ok)
	require.False(t, listed.Indexed)
	require.Equal(t, []drip.VersionComfyNode{}, listed.Nodes)
	require.IsType(t, drip.GetComfyNode404JSONResponse{}, get(unindexed.Version))

	require.NoError(t, active.Update().SetStatus(schema.NodeVersionStatusPending).Exec(ctx))
	require.IsType(t, drip.ListComfyNodes404JSONResponse{}, list(active.Version))
	require.IsType(t, drip.GetComfyNode404JSONResponse{}, get(active.Version))
	require.NoError(t, active.Update().SetStatus(schema.NodeVersionStatusDeleted).Exec(ctx))
	require.IsType(t, drip.ListComfyNodes404JSONResponse{}, list(active.Version))
	require.IsType(t, drip.GetComfyNode404JSONResponse{}, get(active.Version))
	require.NoError(t, active.Update().SetStatus(schema.NodeVersionStatusActive).Exec(ctx))
	require.NoError(t, node.Update().SetStatus(schema.NodeStatusDeleted).Exec(ctx))
	require.IsType(t, drip.ListComfyNodes404JSONResponse{}, list(unindexed.Version))
	require.IsType(t, drip.GetComfyNode404JSONResponse{}, get(active.Version))
	require.IsType(t, drip.ListComfyNodes404JSONResponse{}, list("9.9.9"))
}
