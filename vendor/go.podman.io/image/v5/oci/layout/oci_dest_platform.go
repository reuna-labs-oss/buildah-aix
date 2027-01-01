package layout

import (
	"encoding/json"
	"os"

	imgspecv1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// platform returns the platform of the image that manifest m describes, taken
// from the configuration blob that was already written, or nil if it is not
// known. containerd takes an image without a platform in the index for a Linux
// one, and does not import it on other systems.
func (d *ociImageDestination) platform(m []byte, mimeType string) *imgspecv1.Platform {
	if mimeType != imgspecv1.MediaTypeImageManifest {
		return nil
	}
	var man imgspecv1.Manifest
	if err := json.Unmarshal(m, &man); err != nil || man.Config.MediaType != imgspecv1.MediaTypeImageConfig {
		return nil
	}
	path, err := destBlobPath(d.ref, man.Config.Digest, d.sharedBlobDir)
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var config imgspecv1.Image
	if err := json.Unmarshal(b, &config); err != nil || config.OS == "" || config.Architecture == "" {
		return nil
	}
	platform := config.Platform
	return &platform
}
