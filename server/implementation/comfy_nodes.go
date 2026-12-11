package implementation

import (
	"context"
	"encoding/json"
	"registry-backend/drip"
	"registry-backend/ent"
	"registry-backend/tracing"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
)

func (s *DripStrictServerImplementation) ListComfyNodes(ctx context.Context, request drip.ListComfyNodesRequestObject) (drip.ListComfyNodesResponseObject, error) {
	defer tracing.TraceDefaultSegment(ctx, "DripStrictServerImplementation.ListComfyNodes")()

	version, err := s.RegistryService.GetPublicVersionComfyNodes(ctx, s.Client, request.NodeId, request.Version)
	if ent.IsNotFound(err) {
		return drip.ListComfyNodes404JSONResponse{Message: "Published version not found"}, nil
	}
	if err != nil {
		log.Ctx(ctx).Error().Err(err).Msg("Failed to list ComfyUI node types")
		return drip.ListComfyNodes500JSONResponse{Message: "Failed to list ComfyUI node types"}, nil
	}

	result := drip.ListComfyNodes200JSONResponse{
		Nodes:   []drip.VersionComfyNode{},
		Indexed: version.ComfyNodeExtractStatus == s.RegistryService.ComfyNodeIndexStatus(),
	}
	if result.Indexed {
		for _, record := range version.Edges.ComfyNodes {
			result.Nodes = append(result.Nodes, versionComfyNode(record))
		}
	}
	return result, nil
}

func versionComfyNode(record *ent.ComfyNode) drip.VersionComfyNode {
	result := drip.VersionComfyNode{Id: record.Name}
	name := record.DisplayName
	category := record.Category
	if len(record.ObjectInfo) > 0 {
		objectInfo := map[string]any(record.ObjectInfo)
		result.Schema = &objectInfo
		if objectName, ok := record.ObjectInfo["display_name"].(string); ok && name == "" {
			name = objectName
		}
		if objectCategory, ok := record.ObjectInfo["category"].(string); ok && objectCategory != "" {
			category = objectCategory
		}
	} else if schema := historicalComfyNodeSchema(record); len(schema) > 0 {
		result.Schema = &schema
	}
	if name != "" {
		result.Name = proto.String(name)
	}
	if category != "" {
		result.Category = proto.String(category)
	}
	return result
}

func historicalComfyNodeSchema(record *ent.ComfyNode) map[string]any {
	result := make(map[string]any)
	for key, value := range map[string]string{
		"description": record.Description,
		"function":    record.Function,
	} {
		if value != "" {
			result[key] = value
		}
	}
	for key, encoded := range map[string]string{
		"input":       record.InputTypes,
		"output":      record.ReturnTypes,
		"output_name": record.ReturnNames,
	} {
		if encoded != "" {
			var value any
			if err := json.Unmarshal([]byte(encoded), &value); err != nil {
				value = encoded
			}
			result[key] = value
		}
	}
	if len(record.OutputIsList) > 0 {
		result["output_is_list"] = record.OutputIsList
	}
	if record.Deprecated {
		result["deprecated"] = true
	}
	if record.Experimental {
		result["experimental"] = true
	}
	return result
}
