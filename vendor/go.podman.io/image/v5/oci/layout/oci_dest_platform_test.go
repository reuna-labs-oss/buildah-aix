package layout

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"
	imgspecv1 "github.com/opencontainers/image-spec/specs-go/v1"
	"go.podman.io/image/v5/pkg/blobinfocache/none"
	"go.podman.io/image/v5/types"
)

func TestPutManifestPlatform(t *testing.T) {
	for _, tc := range []struct {
		config string
		want   *imgspecv1.Platform
	}{
		{`{"architecture":"ppc64","os":"aix","rootfs":{"type":"layers","diff_ids":[]}}`, &imgspecv1.Platform{Architecture: "ppc64", OS: "aix"}},
		{`{"architecture":"arm","variant":"v7","os":"linux"}`, &imgspecv1.Platform{Architecture: "arm", Variant: "v7", OS: "linux"}},
		{`{}`, nil},
	} {
		dir := t.TempDir()
		ref, err := NewReference(dir, "tag")
		if err != nil {
			t.Fatal(err)
		}
		dest, err := ref.NewImageDestination(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer dest.Close()
		info := types.BlobInfo{Digest: digest.FromString(tc.config), Size: int64(len(tc.config))}
		if _, err := dest.PutBlob(t.Context(), bytes.NewReader([]byte(tc.config)), info, none.NoCache, true); err != nil {
			t.Fatal(err)
		}
		m := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":%q,"digest":%q,"size":%d},"layers":[]}`,
			imgspecv1.MediaTypeImageManifest, imgspecv1.MediaTypeImageConfig, info.Digest, info.Size)
		if err := dest.PutManifest(t.Context(), []byte(m), nil); err != nil {
			t.Fatal(err)
		}
		if err := dest.Commit(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "index.json"))
		if err != nil {
			t.Fatal(err)
		}
		var index imgspecv1.Index
		if err := json.Unmarshal(b, &index); err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal(index.Manifests[0].Platform); len(index.Manifests) != 1 || string(got) != mustMarshal(t, tc.want) {
			t.Errorf("config %s: got platform %s", tc.config, got)
		}
	}
}

func mustMarshal(t *testing.T, v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
