package controller

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/validation"
)

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

// secretFile is one key of a Secret and the file it becomes in the secrets directory of the pods.
type secretFile struct {
	File string
	Ref  v1alpha1.SecretKeyRef
}

// secretFiles lists what the pods of a gateway mount, sorted by file. It depends on which backends exist and on their references,
// not on whether the Secrets exist: they are mounted as optional. The token for Prometheus is not one of them: only the operator
// uses it.
func secretFiles(gw *v1alpha1.TopologyGateway, backends map[string]*v1alpha1.InferenceBackend) []secretFile {
	var l []secretFile
	for _, ref := range gw.Spec.Backends {
		b := backends[ref.Name]
		if b == nil {
			continue
		}
		if r := tokenRef(b); r != nil {
			l = append(l, secretFile{b.Name, *r})
		}
	}
	if r := gw.Spec.GatewayAuth.APIKeySecretRef; (gw.Spec.GatewayAuth.Enabled || oidcEnabled(gw)) && r.IsSet() {
		l = append(l, secretFile{config.GatewayKeysFile, v1alpha1.SecretKeyRef(*r)})
	}
	if r := gw.Spec.AdminAPI.AuthSecretRef; r.IsSet() {
		l = append(l, secretFile{config.AdminKeyFile, v1alpha1.SecretKeyRef(*r)})
	}
	slices.SortFunc(l, func(a, b secretFile) int { return strings.Compare(a.File, b.File) })
	return l
}

// tokenRef returns the reference of a secret-backed backend, or nil when there is none or it cannot be mounted.
func tokenRef(b *v1alpha1.InferenceBackend) *v1alpha1.SecretKeyRef {
	a := &b.Spec.Auth
	if (a.Mode != v1alpha1.AuthModeSecret && a.Mode != "") || a.TokenSecretRef == nil || len(validation.SecretKeyRef(a.TokenSecretRef)) > 0 {
		return nil
	}
	return a.TokenSecretRef
}

// secretState is all that is kept of the Secrets after they were read.
type secretState struct {
	problems map[v1alpha1.SecretKeyRef]string
	digest   string
}

func (s secretState) problem(r v1alpha1.SecretKeyRef) string {
	if p, ok := s.problems[r]; ok {
		return p
	}
	return "the Secret reference is not usable"
}

// readSecrets reads the referenced keys straight from the API server: secret data never enters the cache. The digest covers every
// reference and value, and is salted with the UID of the gateway.
func readSecrets(ctx context.Context, live client.Reader, gw *v1alpha1.TopologyGateway, files []secretFile) (secretState, error) {
	st := secretState{problems: map[v1alpha1.SecretKeyRef]string{}}
	secrets := map[string]*corev1.Secret{}
	h := hmac.New(sha256.New, []byte(gw.UID))
	for _, f := range files {
		s, read := secrets[f.Ref.Name]
		if !read {
			var err error
			if s, err = readSecret(ctx, live, gw.Namespace, f.Ref.Name); err != nil {
				return st, err
			}
			secrets[f.Ref.Name] = s
		}
		p := secretProblem(s, f.Ref)
		st.problems[f.Ref] = p
		var v []byte
		if s != nil {
			v = s.Data[f.Ref.Key]
		}
		digestPart(h, []byte(f.File), []byte(f.Ref.Name), []byte(f.Ref.Key), []byte(p), v)
	}
	st.digest = hex.EncodeToString(h.Sum(nil))[:16]
	return st, nil
}

// digestPart writes length-prefixed fields, so that moving bytes from one field to the next changes the digest.
func digestPart(h hash.Hash, parts ...[]byte) {
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:", len(p))
		_, _ = h.Write(p)
	}
}

// readSecret returns nil when the Secret does not exist.
func readSecret(ctx context.Context, live client.Reader, namespace, name string) (*corev1.Secret, error) {
	s := &corev1.Secret{}
	if err := live.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, s); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading Secret %q: %w", name, err)
	}
	return s, nil
}

func secretProblem(s *corev1.Secret, r v1alpha1.SecretKeyRef) string {
	if s == nil {
		return fmt.Sprintf("Secret %q not found", r.Name)
	}
	v, ok := s.Data[r.Key]
	if !ok {
		return fmt.Sprintf("Secret %q has no key %q", r.Name, r.Key)
	}
	if len(strings.TrimSpace(string(v))) == 0 {
		return fmt.Sprintf("key %q of Secret %q is empty", r.Key, r.Name)
	}
	return ""
}
