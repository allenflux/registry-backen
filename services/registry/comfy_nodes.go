package dripservices

import (
	"context"
	"registry-backend/ent"
	"registry-backend/ent/comfynode"
	"registry-backend/ent/node"
	"registry-backend/ent/nodeversion"
	"registry-backend/ent/predicate"
	"registry-backend/ent/schema"
	"registry-backend/ent/storagefile"
)

// GetPublicVersionComfyNodes looks up the package version with the same
// publication filter used by version reads, then loads its indexed node types.
func (s *RegistryService) GetPublicVersionComfyNodes(ctx context.Context, client *ent.Client, nodeID, version string) (*ent.NodeVersion, error) {
	query := s.comfyNodesVersionQuery(client, nodeID, version)
	if !s.selfhostedComfyNodeVisibility() {
		query.Where(
			nodeversion.HasNodeWith(node.StatusEQ(schema.NodeStatusActive)),
			nodeversion.StatusNotIn(schema.NodeVersionStatusBanned, schema.NodeVersionStatusDeleted),
		)
	}
	return query.WithComfyNodes(func(nodes *ent.ComfyNodeQuery) {
		nodes.Order(ent.Asc(comfynode.FieldName), ent.Asc(comfynode.FieldID))
	}).Only(ctx)
}

func (s *RegistryService) selfhostedComfyNodeVisibility() bool {
	return s.config != nil && (s.config.DripEnv == "selfhosted" || s.config.NodePackStorageDir != "")
}

func (s *RegistryService) ComfyNodeIndexStatus() schema.ComfyNodeExtractStatus {
	if s.selfhostedComfyNodeVisibility() {
		return schema.ComfyNodeExtractStatusVerified
	}
	return schema.ComfyNodeExtractStatusSuccess
}

func (s *RegistryService) comfyNodesVersionQuery(client *ent.Client, nodeID, version string) *ent.NodeVersionQuery {
	query := s.publishedVersions(client.NodeVersion.Query()).Where(
		nodeversion.NodeIDEQ(nodeID),
		nodeversion.VersionEQ(version),
	)
	if s.selfhostedComfyNodeVisibility() {
		query.Where(
			nodeversion.HasNodeWith(node.StatusEQ(schema.NodeStatusActive)),
			nodeversion.StatusEQ(schema.NodeVersionStatusActive),
		)
	}
	return query
}

func (s *RegistryService) indexedComfyVersion(match ...predicate.ComfyNode) predicate.NodeVersion {
	artifact := nodeversion.HasStorageFileWith(storagefile.FileURLNEQ(""))
	if s.config != nil && s.config.NodePackBaseURL != nil {
		artifact = nodeversion.HasStorageFileWith(
			storagefile.BucketNameEQ(s.config.CloudStorageBucketName),
			storagefile.FilePathNotIn("", "."),
		)
	}
	return nodeversion.And(
		nodeversion.HasNodeWith(node.StatusEQ(schema.NodeStatusActive)),
		nodeversion.StatusEQ(schema.NodeVersionStatusActive),
		nodeversion.StatusReasonNEQ(awaitingLocalNodeUpload),
		nodeversion.ComfyNodeExtractStatusEQ(s.ComfyNodeIndexStatus()),
		nodeversion.HasComfyNodesWith(match...),
		artifact,
	)
}

func (s *RegistryService) FindIndexedComfyNodeVersions(ctx context.Context, client *ent.Client, classType string) ([]*ent.NodeVersion, error) {
	return client.NodeVersion.Query().
		Where(s.indexedComfyVersion(comfynode.NameEQ(classType))).
		WithNode().
		WithStorageFile().
		Order(ent.Desc(nodeversion.FieldCreateTime), ent.Asc(nodeversion.FieldID)).
		All(ctx)
}
