package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	NodeManifestFilename = "comfy-nodes.json"
	MaxNodeManifestBytes = 2 << 20
	MaxComfyNodeIDBytes  = 256
	maxManifestNodes     = 512
	maxNodeSchemaBytes   = 256 << 10
	maxManifestJSONDepth = 64
	maxNodeLabelBytes    = 512
)

// NodeManifest describes the ComfyUI node classes contributed by one package version.
type NodeManifest struct {
	Version int                 `json:"version"`
	Nodes   []NodeManifestEntry `json:"nodes"`
}

// NodeManifestEntry identifies a ComfyUI node and optionally carries its object_info schema.
type NodeManifestEntry struct {
	ID       string          `json:"id"`
	Name     string          `json:"name,omitempty"`
	Category string          `json:"category,omitempty"`
	Schema   json.RawMessage `json:"schema,omitempty"`
}

// ParseNodeManifest reads the same bounded JSON used by the optional root ZIP sidecar.
// An explicit empty nodes array yields a non-nil manifest with no entries.
func ParseNodeManifest(reader io.Reader) (*NodeManifest, error) {
	data, err := io.ReadAll(io.LimitReader(reader, MaxNodeManifestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("could not read node manifest: %w", err)
	}
	if len(data) > MaxNodeManifestBytes {
		return nil, errors.New("node manifest exceeds the 2 MiB size limit")
	}
	if !utf8.Valid(data) {
		return nil, errors.New("node manifest must be UTF-8")
	}
	if err := validateManifestJSON(data); err != nil {
		return nil, fmt.Errorf("invalid node manifest JSON: %w", err)
	}

	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil ||
		len(envelope) != 2 || envelope["version"] == nil || envelope["nodes"] == nil {
		return nil, errors.New("node manifest must contain exactly version and nodes")
	}

	manifest := &NodeManifest{}
	if err := json.Unmarshal(envelope["version"], &manifest.Version); err != nil || manifest.Version != 1 {
		return nil, errors.New("node manifest version must be 1")
	}
	var records []json.RawMessage
	if err := json.Unmarshal(envelope["nodes"], &records); err != nil || records == nil {
		return nil, errors.New("node manifest nodes must be an array")
	}
	if len(records) > maxManifestNodes {
		return nil, fmt.Errorf("node manifest cannot contain more than %d nodes", maxManifestNodes)
	}

	manifest.Nodes = make([]NodeManifestEntry, 0, len(records))
	used := make(map[string]struct{}, len(records))
	for index, record := range records {
		node, err := parseNodeManifestEntry(record)
		if err != nil {
			return nil, fmt.Errorf("node manifest entry %d: %w", index+1, err)
		}
		if _, duplicate := used[node.ID]; duplicate {
			return nil, fmt.Errorf("node manifest contains duplicate node ID %q", node.ID)
		}
		used[node.ID] = struct{}{}
		manifest.Nodes = append(manifest.Nodes, node)
	}
	return manifest, nil
}

func parseNodeManifestEntry(raw json.RawMessage) (NodeManifestEntry, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return NodeManifestEntry{}, errors.New("must be an object")
	}

	var node NodeManifestEntry
	for key, value := range fields {
		switch key {
		case "id":
			if err := readNodeManifestLabel(value, &node.ID, MaxComfyNodeIDBytes); err != nil {
				return NodeManifestEntry{}, fmt.Errorf("invalid id: %w", err)
			}
		case "name":
			if err := readNodeManifestLabel(value, &node.Name, maxNodeLabelBytes); err != nil {
				return NodeManifestEntry{}, fmt.Errorf("invalid name: %w", err)
			}
		case "category":
			if err := readNodeManifestLabel(value, &node.Category, maxNodeLabelBytes); err != nil {
				return NodeManifestEntry{}, fmt.Errorf("invalid category: %w", err)
			}
		case "schema":
			node.Schema = value
		default:
			return NodeManifestEntry{}, fmt.Errorf("unknown field %q", key)
		}
	}

	if strings.TrimSpace(node.ID) == "" {
		return NodeManifestEntry{}, errors.New("id must contain a non-whitespace character")
	}

	if node.Schema != nil {
		if len(node.Schema) > maxNodeSchemaBytes {
			return NodeManifestEntry{}, errors.New("schema exceeds the 256 KiB size limit")
		}
		var objectInfo map[string]json.RawMessage
		if err := json.Unmarshal(node.Schema, &objectInfo); err != nil || objectInfo == nil {
			return NodeManifestEntry{}, errors.New("schema must be a per-node object_info object")
		}
		var schemaID string
		if err := json.Unmarshal(objectInfo["name"], &schemaID); err != nil || schemaID != node.ID {
			return NodeManifestEntry{}, errors.New("schema.name must match the node ID")
		}
	}
	return node, nil
}

func readNodeManifestLabel(raw json.RawMessage, target *string, limit int) error {
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, target) != nil {
		return errors.New("must be a string")
	}
	if len(*target) > limit {
		return fmt.Errorf("must not exceed %d UTF-8 bytes", limit)
	}
	if strings.ContainsFunc(*target, unicode.IsControl) {
		return errors.New("must not contain control characters")
	}
	return nil
}

// Preserve schemas as JSON but reject ambiguous keys, excessively nested values,
// and values that cannot be stored safely in the Registry's JSON columns.
func validateManifestJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := inspectManifestJSON(decoder, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("expected exactly one JSON value")
	}
	return nil
}

func inspectManifestJSON(decoder *json.Decoder, depth int) error {
	if depth > maxManifestJSONDepth {
		return fmt.Errorf("nesting exceeds %d levels", maxManifestJSONDepth)
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch value := token.(type) {
	case string:
		if strings.IndexByte(value, 0) >= 0 {
			return errors.New("JSON strings must not contain NUL")
		}
	case json.Number:
		// Bound precision and scale before passing values to the JSON column.
		number := value.String()
		if len(number) > 128 {
			return errors.New("JSON number is too long")
		}
		if index := strings.IndexAny(number, "eE"); index >= 0 {
			exponent, err := strconv.Atoi(number[index+1:])
			if err != nil || exponent < -400 || exponent > 400 {
				return errors.New("JSON number exponent is out of range")
			}
		}
		if _, err := value.Float64(); err != nil {
			return errors.New("JSON number is out of range")
		}
	case json.Delim:
		switch value {
		case '{':
			keys := make(map[string]struct{})
			for decoder.More() {
				keyToken, err := decoder.Token()
				if err != nil {
					return err
				}
				key, ok := keyToken.(string)
				if !ok || strings.IndexByte(key, 0) >= 0 {
					return errors.New("invalid JSON object key")
				}
				if _, duplicate := keys[key]; duplicate {
					return errors.New("duplicate JSON object key")
				}
				keys[key] = struct{}{}
				if err := inspectManifestJSON(decoder, depth+1); err != nil {
					return err
				}
			}
		case '[':
			for decoder.More() {
				if err := inspectManifestJSON(decoder, depth+1); err != nil {
					return err
				}
			}
		default:
			return errors.New("unexpected JSON delimiter")
		}
		_, err := decoder.Token()
		return err
	}
	return nil
}
