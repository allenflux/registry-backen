package dripservices

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"registry-backend/db"
	"registry-backend/drip"
	"registry-backend/ent"
	"registry-backend/ent/node"
	"registry-backend/ent/nodeversion"
	"registry-backend/ent/predicate"
	"registry-backend/ent/publisher"
	"registry-backend/ent/schema"
	"registry-backend/gateways/storage"

	"github.com/Masterminds/semver/v3"
)

var ErrLocalRestoreVersionUnavailable = errors.New("this version cannot be restored; publish a new version")

func (s *RegistryService) SupportsLocalRestore() bool {
	return s.config != nil && s.config.DripEnv == "selfhosted" && s.config.NodePackStorageDir != ""
}

// ReserveLocalRestore issues a restore upload without making the package visible.
// Previously published coordinates keep their original version and storage rows.
func (s *RegistryService) ReserveLocalRestore(
	ctx context.Context, client *ent.Client, n *ent.Node, requested *drip.NodeVersion,
) (*NodeVersionCreation, error) {
	if requested.Version == nil {
		return nil, errors.New("node version is required")
	}
	version, err := semver.NewVersion(*requested.Version)
	if err != nil {
		return nil, err
	}
	bucket := s.config.CloudStorageBucketName
	object := fmt.Sprintf("%s/%s/%s/node.zip", n.PublisherID, n.ID, version)
	signer, ok := s.storageService.(interface {
		GenerateRestoreSignedURL(bucket, object string, deletedAt time.Time) (string, error)
	})
	if !ok {
		return nil, errors.New("node archive storage does not support restoration")
	}
	signedURL, err := signer.GenerateRestoreSignedURL(bucket, object, n.UpdateTime)
	if err != nil {
		return nil, fmt.Errorf("sign restore upload: %w", err)
	}

	restorable := client.NodeVersion.Query().Where(
		nodeversion.NodeIDEQ(n.ID), nodeversion.VersionEQ(version.String()),
		localUploadObject(bucket, object),
		nodeversion.StatusIn(schema.NodeVersionStatusActive, schema.NodeVersionStatusPending),
	)
	nv, err := restorable.Only(ctx)
	if ent.IsNotFound(err) {
		created, createErr := s.CreateNodeVersion(ctx, client, n.PublisherID, n.ID, requested)
		switch {
		case createErr == nil:
			nv, err = created.NodeVersion, nil
		case ent.IsConstraintError(createErr):
			// Another request may just have reserved the same version.
			nv, err = restorable.Only(ctx)
			if ent.IsNotFound(err) {
				return nil, ErrLocalRestoreVersionUnavailable
			}
		default:
			return nil, createErr
		}
	}
	if err != nil {
		return nil, fmt.Errorf("find version for restoration: %w", err)
	}
	return &NodeVersionCreation{NodeVersion: nv, SignedUrl: signedURL}, nil
}

func (s *RegistryService) localRestoreTarget(object string) (predicate.Node, predicate.NodeVersion, error) {
	parts := strings.Split(object, "/")
	if len(parts) != 4 || parts[3] != "node.zip" {
		return nil, nil, storage.ErrRestoreConflict
	}
	owner, nodeID, version := parts[0], parts[1], parts[2]
	owned := node.And(node.IDEQ(nodeID), node.PublisherIDEQ(owner),
		node.HasPublisherWith(publisher.StatusEQ(schema.PublisherStatusTypeActive)))
	artifact := nodeversion.And(nodeversion.NodeIDEQ(nodeID), nodeversion.VersionEQ(version),
		localUploadObject(s.config.CloudStorageBucketName, object))
	return owned, artifact, nil
}

// AllowNewLocalRestoreZIP is consulted when storage has no original to compare.
// Only an unpublished reservation in the same deletion generation may create one.
func (s *RegistryService) AllowNewLocalRestoreZIP(ctx context.Context, client *ent.Client, object string, deletedAt time.Time) error {
	owned, artifact, err := s.localRestoreTarget(object)
	if err != nil {
		return err
	}
	version, err := client.NodeVersion.Query().Where(artifact,
		nodeversion.HasNodeWith(owned, node.StatusEQ(schema.NodeStatusDeleted), node.UpdateTimeEQ(deletedAt))).Only(ctx)
	if ent.IsNotFound(err) {
		return storage.ErrRestoreConflict
	}
	if err != nil {
		return fmt.Errorf("check restore upload reservation: %w", err)
	}
	if version.Status != schema.NodeVersionStatusPending || version.StatusReason != awaitingLocalNodeUpload {
		return storage.ErrRestoreOriginalMissing
	}
	return nil
}

// CompleteLocalNodeRestore is called only for a signed restore upload with a
// validated, durable archive. The deletion timestamp prevents old URLs from
// restoring a package after a newer deletion.
func (s *RegistryService) CompleteLocalNodeRestore(ctx context.Context, client *ent.Client, object string, deletedAt time.Time) error {
	owned, artifact, err := s.localRestoreTarget(object)
	if err != nil {
		return err
	}

	changed, err := db.WithTxResult(ctx, client, func(tx *ent.Tx) (bool, error) {
		restored, err := tx.Node.Update().
			Where(owned, node.StatusEQ(schema.NodeStatusDeleted), node.UpdateTimeEQ(deletedAt)).
			SetStatus(schema.NodeStatusActive).
			Save(ctx)
		if err != nil {
			return false, fmt.Errorf("restore package: %w", err)
		}
		if restored == 0 {
			// Only acknowledge a retry when the exact version is already live.
			complete, err := tx.NodeVersion.Query().Where(artifact, nodeversion.StatusEQ(schema.NodeVersionStatusActive),
				nodeversion.HasNodeWith(owned, node.StatusEQ(schema.NodeStatusActive))).Exist(ctx)
			if err != nil {
				return false, err
			}
			if complete {
				return false, nil
			}
			return false, storage.ErrRestoreConflict
		}
		versions, err := tx.NodeVersion.Update().Where(artifact,
			nodeversion.StatusIn(schema.NodeVersionStatusActive, schema.NodeVersionStatusPending)).
			SetStatus(schema.NodeVersionStatusActive).SetStatusReason("").Save(ctx)
		if err != nil {
			return false, fmt.Errorf("publish restored version: %w", err)
		}
		if versions != 1 {
			return false, storage.ErrRestoreConflict
		}
		return true, nil
	})
	if changed {
		s.catalogRevision.Add(1)
	}
	return err
}
