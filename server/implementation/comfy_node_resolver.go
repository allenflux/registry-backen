package implementation

import (
	"context"
	"registry-backend/drip"
	"registry-backend/gateways/storage"
	"registry-backend/tracing"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Masterminds/semver/v3"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
)

func (s *DripStrictServerImplementation) ResolveComfyNode(ctx context.Context, request drip.ResolveComfyNodeRequestObject) (drip.ResolveComfyNodeResponseObject, error) {
	defer tracing.TraceDefaultSegment(ctx, "DripStrictServerImplementation.ResolveComfyNode")()

	classType := request.Params.ClassType
	if len(classType) > storage.MaxComfyNodeIDBytes || !utf8.ValidString(classType) ||
		strings.ContainsRune(classType, 0) || strings.TrimSpace(classType) == "" {
		return drip.ResolveComfyNode400JSONResponse{
			Message: "class_type must be nonblank UTF-8, at most 256 bytes, and contain no NUL characters",
		}, nil
	}
	versions, err := s.RegistryService.FindIndexedComfyNodeVersions(ctx, s.Client, classType)
	if err != nil {
		log.Ctx(ctx).Error().Err(err).Msg("Failed to resolve ComfyUI node type")
		return drip.ResolveComfyNode500JSONResponse{Message: "Failed to resolve ComfyUI node type"}, nil
	}

	type selection struct {
		candidate drip.ComfyNodePackageCandidate
		release   *semver.Version
	}
	newest := make(map[string]selection)
	for _, version := range versions {
		downloadURL := s.apiNodeVersion(version).DownloadUrl
		if downloadURL == nil || *downloadURL == "" {
			continue
		}
		// Prefer higher semantic versions. The query orders equal or historical
		// non-semantic releases by creation time so the first match wins ties.
		release, _ := semver.NewVersion(version.Version)
		current, exists := newest[version.NodeID]
		if exists && (release == nil || current.release != nil && !release.GreaterThan(current.release)) {
			continue
		}
		candidate := drip.ComfyNodePackageCandidate{NodeId: version.NodeID, Version: version.Version}
		if node := version.Edges.Node; node != nil && node.Name != "" {
			candidate.Name = proto.String(node.Name)
		}
		newest[version.NodeID] = selection{candidate: candidate, release: release}
	}

	candidates := make([]drip.ComfyNodePackageCandidate, 0, len(newest))
	for _, selected := range newest {
		candidates = append(candidates, selected.candidate)
	}
	slices.SortFunc(candidates, func(a, b drip.ComfyNodePackageCandidate) int {
		return strings.Compare(a.NodeId, b.NodeId)
	})
	return drip.ResolveComfyNode200JSONResponse{Candidates: candidates}, nil
}
