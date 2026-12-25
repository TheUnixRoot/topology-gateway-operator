// Package docs embeds the OpenAPI document of the gateway, which the admin API serves.
package docs

import (
	"bytes"
	_ "embed"
	"sync"

	"sigs.k8s.io/yaml"
)

//go:embed openapi.yaml
var openAPI []byte

var openAPIJSON = sync.OnceValues(func() ([]byte, error) { return yaml.YAMLToJSONStrict(openAPI) })

// OpenAPIYAML returns the document as it was written. The caller owns the slice.
func OpenAPIYAML() []byte { return bytes.Clone(openAPI) }

// OpenAPIJSON returns the document as JSON. It is converted once; the caller owns the slice.
func OpenAPIJSON() ([]byte, error) {
	b, err := openAPIJSON()
	return bytes.Clone(b), err
}
