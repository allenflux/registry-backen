package dripservices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"registry-backend/db"
	"registry-backend/ent"
	"registry-backend/ent/comfynode"
	"registry-backend/ent/node"
	"registry-backend/ent/nodeversion"
	"registry-backend/ent/schema"
	"registry-backend/ent/storagefile"
	"registry-backend/gateways/storage"
)

// StoreVerifiedNodeManifest applies trusted runtime verification to an immutable, active version.
func (s *RegistryService) StoreVerifiedNodeManifest(ctx context.Context, client *ent.Client, nodeID, version, archiveDigest string, manifest *storage.NodeManifest) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	active := nodeversion.And(nodeversion.NodeIDEQ(nodeID), nodeversion.VersionEQ(version),
		nodeversion.StatusEQ(schema.NodeVersionStatusActive),
		nodeversion.HasNodeWith(node.StatusEQ(schema.NodeStatusActive)))
	published, err := client.NodeVersion.Query().Where(active).WithStorageFile().Only(ctx)
	if err != nil {
		return err
	}
	if published.ComfyNodeExtractStatus == schema.ComfyNodeExtractStatusVerified {
		return ErrComfyNodesAlreadyExist
	}
	file := published.Edges.StorageFile
	if file == nil {
		return fs.ErrNotExist
	}
	// The immutable archive may need to be read from S3. Hold the database
	// lock only while committing the index, after verifying the actual bytes.
	if err := storage.VerifyLocalArtifactSHA256(ctx, s.storageService, file.BucketName, file.FilePath, archiveDigest); err != nil {
		return err
	}
	err = db.WithTx(ctx, client, func(tx *ent.Tx) error {
		nv, err := tx.NodeVersion.Query().
			Where(active, nodeversion.IDEQ(published.ID),
				nodeversion.HasStorageFileWith(storagefile.IDEQ(file.ID),
					storagefile.BucketNameEQ(file.BucketName), storagefile.FilePathEQ(file.FilePath))).
			ForUpdate().Only(ctx)
		if err != nil {
			return err
		}
		if nv.ComfyNodeExtractStatus == schema.ComfyNodeExtractStatusVerified {
			return ErrComfyNodesAlreadyExist
		}
		if _, err := tx.ComfyNode.Delete().Where(comfynode.NodeVersionIDEQ(nv.ID)).Exec(ctx); err != nil {
			return err
		}
		return saveLocalNodeManifest(ctx, tx, nv, manifest)
	})
	if err == nil {
		s.catalogRevision.Add(1)
	}
	return err
}

func saveLocalNodeManifest(ctx context.Context, tx *ent.Tx, nv *ent.NodeVersion, manifest *storage.NodeManifest) error {
	creates := make([]*ent.ComfyNodeCreate, 0, len(manifest.Nodes))
	for _, item := range manifest.Nodes {
		record := tx.ComfyNode.Create().SetName(item.ID).SetNodeVersionID(nv.ID)
		var objectInfo map[string]any
		if len(item.Schema) != 0 {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(item.Schema, &fields); err != nil {
				return fmt.Errorf("decode object_info for %q: %w", item.ID, err)
			}
			if fields == nil {
				return errors.New("object_info must be an object")
			}
			decoder := json.NewDecoder(strings.NewReader(string(item.Schema)))
			decoder.UseNumber()
			if err := decoder.Decode(&objectInfo); err != nil {
				return fmt.Errorf("decode object_info for %q: %w", item.ID, err)
			}
			record.SetObjectInfo(objectInfo)
			if raw, ok := fields["input"]; ok && string(raw) != "null" {
				record.SetInputTypes(string(raw))
			}
			if raw, ok := fields["output"]; ok && string(raw) != "null" {
				record.SetReturnTypes(string(raw))
			}
			if raw, ok := fields["output_name"]; ok && string(raw) != "null" {
				record.SetReturnNames(string(raw))
			}
			var outputLists []bool
			if json.Unmarshal(fields["output_is_list"], &outputLists) == nil && outputLists != nil {
				record.SetOutputIsList(outputLists)
			}
			if description, ok := objectInfo["description"].(string); ok {
				record.SetDescription(description)
			}
			if deprecated, ok := objectInfo["deprecated"].(bool); ok {
				record.SetDeprecated(deprecated)
			}
			if experimental, ok := objectInfo["experimental"].(bool); ok {
				record.SetExperimental(experimental)
			}
		}
		if item.Name == "" {
			item.Name, _ = objectInfo["display_name"].(string)
		}
		if item.Category == "" {
			item.Category, _ = objectInfo["category"].(string)
		}
		record.SetDisplayName(item.Name).SetCategory(item.Category)
		creates = append(creates, record)
	}
	if len(creates) > 0 {
		if err := tx.ComfyNode.CreateBulk(creates...).Exec(ctx); err != nil {
			return fmt.Errorf("store node index: %w", err)
		}
	}
	return nv.Update().SetComfyNodeExtractStatus(schema.ComfyNodeExtractStatusVerified).Exec(ctx)
}
