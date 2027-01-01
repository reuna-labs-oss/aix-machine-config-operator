// Package manifests only holds the check of the manifests in this directory.
package manifests

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

// ownImage is replaced by `make manifests`, which refuses to run without an
// image. It is no valid image reference, so a Deployment that is applied as it
// is fails with InvalidImageName rather than pulling something from somewhere.
const ownImage = "AMCO_IMAGE_NOT_SET"

func TestManifests(t *testing.T) {
	files, err := filepath.Glob("*.yaml")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	seen := map[string]string{}
	deployments := 0
	for _, f := range files {
		data, err := os.ReadFile(f)
		require.NoError(t, err)
		for i, doc := range bytes.Split(data, []byte("\n---\n")) {
			var o struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
				Metadata   struct{ Name, Namespace string }
			}
			require.NoError(t, yaml.Unmarshal(doc, &o), "%s, document %d", f, i)
			assert.NotEmpty(t, o.APIVersion, "%s, document %d: apiVersion", f, i)
			assert.NotEmpty(t, o.Metadata.Name, "%s, document %d: name", f, i)
			id := o.Kind + " " + o.Metadata.Namespace + "/" + o.Metadata.Name
			assert.Empty(t, seen[id], "%s is in %s and %s", id, seen[id], f)
			seen[id] = f
			if o.Kind != "Deployment" {
				continue
			}
			deployments++
			var d appsv1.Deployment
			require.NoError(t, yaml.UnmarshalStrict(doc, &d), f)
			for _, c := range d.Spec.Template.Spec.Containers {
				assert.Equal(t, ownImage, c.Image, "%s: container %s", f, c.Name)
			}
		}
	}
	assert.Equal(t, 2, deployments)
}
