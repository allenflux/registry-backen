package storage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"
	"testing"
)

func TestParseNodeManifest(t *testing.T) {
	const schema = `{"name":"Example.Node (β)","description":"a\nb","input":{"required":{"value":["INT",{"default":18446744073709551615}]}},"future_field":[true,3.7]}`
	manifest, err := ParseNodeManifest(strings.NewReader(`{"version":1,"nodes":[
		{"id":"Example.Node (β)","name":"示例节点","category":"image/filters","schema":` + schema + `},
		{"id":" Example/Workflow\\Class ","schema":{"name":" Example/Workflow\\Class "}},
		{"id":"OtherNode"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Version != 1 || len(manifest.Nodes) != 3 {
		t.Fatalf("unexpected parsed manifest: %+v", manifest)
	}
	node := manifest.Nodes[0]
	if node.ID != "Example.Node (β)" || node.Name != "示例节点" || node.Category != "image/filters" || string(node.Schema) != schema {
		t.Fatalf("node fields or raw schema changed: %+v", node)
	}
	if got := manifest.Nodes[1].ID; got != " Example/Workflow\\Class " {
		t.Fatalf("opaque workflow ID changed: %q", got)
	}
	if manifest.Nodes[2].ID != "OtherNode" || manifest.Nodes[2].Schema != nil {
		t.Fatalf("schema should be optional: %+v", manifest.Nodes[2])
	}

	empty, err := ParseNodeManifest(strings.NewReader(`{"version":1,"nodes":[]}`))
	if err != nil || empty == nil || empty.Nodes == nil || len(empty.Nodes) != 0 {
		t.Fatalf("explicitly empty manifest must be distinguishable: %+v %v", empty, err)
	}
}

func TestRejectsInvalidNodeManifest(t *testing.T) {
	rows := make([]string, maxManifestNodes+1)
	for index := range rows {
		rows[index] = fmt.Sprintf(`{"id":"Node_%d"}`, index)
	}

	tests := []struct {
		name string
		body string
	}{
		{"trailing data", `{"version":1,"nodes":[]}{}`},
		{"unknown envelope field", `{"version":1,"nodes":[],"package":"other"}`},
		{"incorrect envelope spelling", `{"Version":1,"nodes":[]}`},
		{"missing array", `{"version":1}`},
		{"null array", `{"version":1,"nodes":null}`},
		{"non-array", `{"version":1,"nodes":{}}`},
		{"incorrect version", `{"version":2,"nodes":[]}`},
		{"duplicate key", `{"version":1,"version":1,"nodes":[]}`},
		{"duplicate nested key", `{"version":1,"nodes":[{"id":"N","schema":{"name":"N","input":{"x":1,"x":2}}}]}`},
		{"duplicate node ID", `{"version":1,"nodes":[{"id":"Node"},{"id":"Node"}]}`},
		{"null record", `{"version":1,"nodes":[null]}`},
		{"unknown record field", `{"version":1,"nodes":[{"id":"Node","origin":"other"}]}`},
		{"incorrect record spelling", `{"version":1,"nodes":[{"ID":"Node"}]}`},
		{"null optional label", `{"version":1,"nodes":[{"id":"Node","name":null}]}`},
		{"control in label", `{"version":1,"nodes":[{"id":"Node","name":"first\nsecond"}]}`},
		{"whitespace-only id", `{"version":1,"nodes":[{"id":"   "}]}`},
		{"control in id", `{"version":1,"nodes":[{"id":"Before\nAfter"}]}`},
		{"overlong id", `{"version":1,"nodes":[{"id":"` + strings.Repeat("x", MaxComfyNodeIDBytes+1) + `"}]}`},
		{"schema is null", `{"version":1,"nodes":[{"id":"Node","schema":null}]}`},
		{"schema is a list", `{"version":1,"nodes":[{"id":"Node","schema":[]}]}`},
		{"schema ID mismatch", `{"version":1,"nodes":[{"id":"Node","schema":{"name":"Other"}}]}`},
		{"schema missing name", `{"version":1,"nodes":[{"id":"Node","schema":{"input":{}}}]}`},
		{"schema NUL string", `{"version":1,"nodes":[{"id":"Node","schema":{"name":"Node","description":"\u0000"}}]}`},
		{"schema NUL key", `{"version":1,"nodes":[{"id":"Node","schema":{"name":"Node","input":{"\u0000":1}}}]}`},
		{"schema extreme number", `{"version":1,"nodes":[{"id":"Node","schema":{"name":"Node","value":1e-99999}}]}`},
		{"invalid UTF-8", `{"version":1,"nodes":[{"id":"` + string([]byte{0xff}) + `"}]}`},
		{"oversized schema", `{"version":1,"nodes":[{"id":"Node","schema":{"name":"Node","description":"` + strings.Repeat("x", maxNodeSchemaBytes) + `"}}]}`},
		{"oversized manifest", `{"version":1,"nodes":[]}` + strings.Repeat(" ", MaxNodeManifestBytes)},
		{"oversized node list", `{"version":1,"nodes":[` + strings.Join(rows, ",") + `]}`},
		{"oversized depth", `{"version":1,"nodes":[{"id":"Node","schema":{"name":"Node","input":` + strings.Repeat("[", maxManifestJSONDepth) + "0" + strings.Repeat("]", maxManifestJSONDepth) + `}}]}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if manifest, err := ParseNodeManifest(strings.NewReader(test.body)); err == nil || manifest != nil {
				t.Fatalf("invalid manifest passed: %+v %v", manifest, err)
			}
		})
	}
}

func TestValidateNodeZIPReportsManifestPresence(t *testing.T) {
	const object = "team/test-node/1.0.0/node.zip"
	entries := localNodeZIPEntries("team", "test-node", "1.0.0")
	entries[0].body = "raise RuntimeError('archive Python must not execute')\n"
	for _, test := range []struct {
		name    string
		sidecar *localZIPEntry
		count   int
		invalid bool
	}{
		{name: "legacy zip", count: -1},
		{name: "nested sidecar ignored", sidecar: &localZIPEntry{name: "docs/" + NodeManifestFilename, body: "bogus"}, count: -1},
		{name: "explicit empty", sidecar: &localZIPEntry{name: NodeManifestFilename, body: `{"version":1,"nodes":[]}`}},
		{name: "static without schema", sidecar: &localZIPEntry{name: NodeManifestFilename, body: `{"version":1,"nodes":[{"id":"Node"}]}`}, count: 1},
		{name: "empty file rejected", sidecar: &localZIPEntry{name: NodeManifestFilename}, invalid: true},
		{name: "directory rejected", sidecar: &localZIPEntry{name: NodeManifestFilename + "/", mode: fs.ModeDir | 0755}, invalid: true},
		{name: "invalid schema rejected", sidecar: &localZIPEntry{name: NodeManifestFilename, body: `{"version":1,"nodes":[{"id":"Node","schema":{"name":"Other"}}]}`}, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := entries
			if test.sidecar != nil {
				input = append(append([]localZIPEntry(nil), entries...), *test.sidecar)
			}
			archive := makeLocalZIP(t, input)
			manifest, err := ValidateNodeZIP(bytes.NewReader(archive), int64(len(archive)), object)
			if test.invalid {
				if manifest != nil || err == nil {
					t.Fatalf("expected rejection, got %+v %v", manifest, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if test.count == -1 {
				if manifest != nil {
					t.Fatalf("expected absent sidecar: %+v", manifest)
				}
				return
			}
			if manifest == nil || len(manifest.Nodes) != test.count {
				t.Fatalf("unexpected nodes: %+v", manifest)
			}
			data, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ParseNodeManifest(bytes.NewReader(data)); err != nil {
				t.Fatalf("manifest didn't round-trip: %v", err)
			}
		})
	}
}
