package implementation

import (
	"registry-backend/config"
	"registry-backend/ent"
	"registry-backend/ent/schema"
	"testing"
)

func TestNodePackDownloadURL(t *testing.T) {
	origin := "https://storage.googleapis.com/nodes/pub/pack/1.2.3/node.zip"
	base, err := config.ParseNodePackBaseURL("https://packages.example.test/artifacts/")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{CloudStorageBucketName: "nodes", NodePackBaseURL: base}
	for _, tc := range []struct {
		name string
		cfg  *config.Config
		file *ent.StorageFile
		want string
	}{
		{"default", &config.Config{}, &ent.StorageFile{BucketName: "nodes", FilePath: "pub/pack/1.2.3/node.zip", FileURL: origin}, origin},
		{"custom", cfg, &ent.StorageFile{BucketName: "nodes", FilePath: "pub/pack/1.2.3/node.zip", FileURL: origin}, "https://packages.example.test/artifacts/pub/pack/1.2.3/node.zip"},
		{"escaped object name", cfg, &ent.StorageFile{BucketName: "nodes", FilePath: "items/a%20b #.zip"}, "https://packages.example.test/artifacts/items/a%2520b%20%23.zip"},
		{"different bucket", cfg, &ent.StorageFile{BucketName: "archive", FilePath: "old/pkg.zip", FileURL: "https://legacy.example.test/pack.zip"}, ""},
		{"escaped prefix", cfg, &ent.StorageFile{BucketName: "nodes", FilePath: "../other.zip", FileURL: origin}, ""},
		{"missing artifact", cfg, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := DripStrictServerImplementation{config: tc.cfg}
			version := s.apiNodeVersion(&ent.NodeVersion{Edges: ent.NodeVersionEdges{StorageFile: tc.file}})
			if got := *version.DownloadUrl; got != tc.want {
				t.Errorf("downloadUrl = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPrivateRegistryUnavailableVersion(t *testing.T) {
	base, err := config.ParseNodePackBaseURL("https://packs.example.test")
	if err != nil {
		t.Fatal(err)
	}
	s := DripStrictServerImplementation{config: &config.Config{CloudStorageBucketName: "packs", NodePackBaseURL: base}}
	for _, status := range []schema.NodeVersionStatus{schema.NodeVersionStatusBanned, schema.NodeVersionStatusDeleted} {
		nv := &ent.NodeVersion{Status: status, Edges: ent.NodeVersionEdges{StorageFile: &ent.StorageFile{BucketName: "packs", FilePath: "pub/pkg/1.0.0/node.zip"}}}
		if url := *s.apiNodeVersion(nv).DownloadUrl; url != "" {
			t.Errorf("got download URL %q for %s version", url, status)
		}
	}
}
