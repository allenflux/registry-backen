package storage

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/pelletier/go-toml/v2"
)

const (
	maxUnpackedNodeBytes = 2 << 30
	maxNodeZIPEntries    = 20000
	maxNodeManifestBytes = 256 << 10
)

func validateNodeZIP(file io.ReaderAt, size int64, object string) error {
	_, err := ValidateNodeZIP(file, size, object)
	return err
}

// ValidateNodeZIP verifies the archive and returns its optional static node manifest.
// A nil manifest with no error means the ZIP did not contain the root sidecar.
func ValidateNodeZIP(file io.ReaderAt, size int64, object string) (*NodeManifest, error) {
	identity := strings.Split(object, "/")
	if len(identity) != 4 || identity[3] != "node.zip" {
		return nil, errors.New("invalid node ZIP artifact identity")
	}
	archive, err := zip.NewReader(file, size)
	if err != nil {
		return nil, fmt.Errorf("could not open ZIP: %w", err)
	}
	if len(archive.File) > maxNodeZIPEntries {
		return nil, fmt.Errorf("ZIP contains more than %d entries", maxNodeZIPEntries)
	}

	entries := make(map[string]bool, len(archive.File))
	names := make([]string, 0, len(archive.File))
	var remaining uint64 = maxUnpackedNodeBytes
	for _, entry := range archive.File {
		name := strings.TrimSuffix(entry.Name, "/")
		if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\x00") {
			return nil, fmt.Errorf("unsafe ZIP entry path %q", entry.Name)
		}
		if _, ok := entries[name]; ok {
			return nil, fmt.Errorf("duplicate ZIP entry %q", name)
		}
		mode := entry.Mode()
		directory := strings.HasSuffix(entry.Name, "/")
		if directory != mode.IsDir() || (mode.Type() != 0 && mode.Type() != fs.ModeDir) {
			return nil, fmt.Errorf("unsupported ZIP entry type for %q", name)
		}
		if entry.Flags&1 != 0 {
			return nil, fmt.Errorf("encrypted ZIP entry %q is unsupported", name)
		}
		if entry.UncompressedSize64 > remaining {
			return nil, errors.New("ZIP exceeds the 2 GiB unpacked size limit")
		}
		remaining -= entry.UncompressedSize64
		entries[name] = directory
		names = append(names, name)
	}

	if _, ok := entries["install.py"]; ok {
		return nil, errors.New("remove install.py from the ZIP root and run its build steps before upload")
	}
	for _, required := range []string{"__init__.py", "pyproject.toml"} {
		if directory, ok := entries[required]; !ok || directory {
			return nil, fmt.Errorf("ZIP root must contain a regular %s file", required)
		}
	}

	slices.Sort(names)
	for _, name := range names {
		if entries[name] {
			continue
		}
		prefix := name + "/"
		index, _ := slices.BinarySearch(names, prefix)
		if index < len(names) && strings.HasPrefix(names[index], prefix) {
			return nil, fmt.Errorf("ZIP entry %q is nested under regular file %q", names[index], name)
		}
	}

	if directory, ok := entries[NodeManifestFilename]; ok && directory {
		return nil, fmt.Errorf("ZIP root %s must be a regular file", NodeManifestFilename)
	}

	var manifest, nodeManifest bytes.Buffer
	for _, entry := range archive.File {
		checksum := crc32.NewIEEE()
		var output io.Writer = checksum
		if entry.Name == "pyproject.toml" {
			if entry.UncompressedSize64 > maxNodeManifestBytes {
				return nil, errors.New("pyproject.toml exceeds the 256 KiB size limit")
			}
			output = io.MultiWriter(checksum, &manifest)
		} else if entry.Name == NodeManifestFilename {
			if entry.UncompressedSize64 > MaxNodeManifestBytes {
				return nil, fmt.Errorf("%s exceeds the 2 MiB size limit", NodeManifestFilename)
			}
			output = io.MultiWriter(checksum, &nodeManifest)
		}
		reader, err := entry.Open()
		if err != nil {
			return nil, fmt.Errorf("could not open ZIP entry %q: %w", entry.Name, err)
		}
		n, err := io.Copy(output, reader)
		reader.Close()
		if err != nil {
			return nil, fmt.Errorf("could not read ZIP entry %q: %w", entry.Name, err)
		}
		if uint64(n) != entry.UncompressedSize64 || checksum.Sum32() != entry.CRC32 {
			return nil, fmt.Errorf("ZIP entry %q has an invalid size or checksum", entry.Name)
		}
	}

	var metadata map[string]any
	if err := toml.Unmarshal(manifest.Bytes(), &metadata); err != nil {
		return nil, errors.New("invalid pyproject.toml")
	}
	project, _ := metadata["project"].(map[string]any)
	tool, _ := metadata["tool"].(map[string]any)
	comfy, _ := tool["comfy"].(map[string]any)
	nodeName, _ := project["name"].(string)
	versionText, _ := project["version"].(string)
	publisherID, _ := comfy["PublisherId"].(string)
	if strings.ToLower(nodeName) != identity[1] {
		return nil, errors.New("pyproject.toml project.name does not match the node ID")
	}
	version, err := semver.NewVersion(versionText)
	if err != nil || version.String() != identity[2] {
		return nil, errors.New("pyproject.toml project.version does not match the release version")
	}
	if publisherID != identity[0] {
		return nil, errors.New("pyproject.toml tool.comfy.PublisherId does not match the publisher ID")
	}
	if _, ok := entries[NodeManifestFilename]; !ok {
		return nil, nil
	}
	return ParseNodeManifest(&nodeManifest)
}
