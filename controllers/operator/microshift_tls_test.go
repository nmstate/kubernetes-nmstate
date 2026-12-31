/*
Copyright The Kubernetes NMState Authors.


Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/nmstate/kubernetes-nmstate/pkg/cluster"
	nmstatetls "github.com/nmstate/kubernetes-nmstate/pkg/tls"
)

var testAPIServerGVK = schema.GroupVersionKind{Group: "config.openshift.io", Version: "v1", Kind: "APIServer"}

// erroringRESTMapper fails ResourcesFor with err; the other RESTMapper methods
// are delegated to the embedded mapper and are not expected to be called.
type erroringRESTMapper struct {
	meta.RESTMapper
	err error
}

func (m erroringRESTMapper) ResourcesFor(_ schema.GroupVersionResource) ([]schema.GroupVersionResource, error) {
	return nil, m.err
}

// apiserverGetClient intercepts Get calls on the APIServer kind and fails them
// with getErr, simulating how clusters that do not serve config.openshift.io
// report the missing kind.
type apiserverGetClient struct {
	client.Client
	getErr error
	gets   int
}

func (c *apiserverGetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if obj.GetObjectKind().GroupVersionKind().Kind != "APIServer" {
		return c.Client.Get(ctx, key, obj, opts...)
	}
	c.gets++
	return c.getErr
}

var _ = Describe("APIServer TLS profile availability", func() {
	Describe("apiserverAPIAvailable", func() {
		It("reports available when the kind is mapped", func() {
			mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "config.openshift.io", Version: "v1"}})
			mapper.Add(testAPIServerGVK, meta.RESTScopeRoot)

			available, err := apiserverAPIAvailable(mapper)

			Expect(err).NotTo(HaveOccurred())
			Expect(available).To(BeTrue())
		})

		It("reports unavailable when the kind is not served", func() {
			available, err := apiserverAPIAvailable(meta.NewDefaultRESTMapper([]schema.GroupVersion{}))

			Expect(err).NotTo(HaveOccurred())
			Expect(available).To(BeFalse())
		})

		It("propagates unexpected mapper errors", func() {
			boom := errors.New("boom")

			available, err := apiserverAPIAvailable(erroringRESTMapper{RESTMapper: meta.NewDefaultRESTMapper([]schema.GroupVersion{}), err: boom})

			Expect(err).To(MatchError(boom))
			Expect(available).To(BeFalse())
		})
	})

	Describe("resolveTLSProfile", func() {
		It("falls back to the default profile when APIServer is not served", func() {
			cl := &apiserverGetClient{
				Client: fake.NewClientBuilder().Build(),
				getErr: &meta.NoKindMatchError{GroupKind: testAPIServerGVK.GroupKind(), SearchedVersions: []string{"v1"}},
			}
			r := &NMStateReconciler{Client: cl, APIClient: cl, Log: logr.Discard(), IsOpenShift: true}

			profile, err := r.resolveTLSProfile(context.Background())

			Expect(err).NotTo(HaveOccurred())
			Expect(cl.gets).To(Equal(1))
			Expect(profile).NotTo(BeNil())
			Expect(profile.spec).To(Equal(nmstatetls.TLSProfileSpec{}))
			Expect(r.tlsProfileWarning).To(BeEmpty())
			// The serialized profile must round-trip so that operands mounted
			// from the TLS ConfigMap resolve the same defaults.
			var roundTripped nmstatetls.TLSProfileSpec
			Expect(json.Unmarshal([]byte(profile.json), &roundTripped)).To(Succeed())
			Expect(roundTripped).To(Equal(profile.spec))
			_, unsupported, validateErr := nmstatetls.NewTLSConfigFromProfile(profile.spec)
			Expect(validateErr).NotTo(HaveOccurred())
			Expect(unsupported.IsEmpty()).To(BeTrue())
		})

		It("renders a fallback profile the handler can consume", func() {
			cl := &apiserverGetClient{
				Client: fake.NewClientBuilder().Build(),
				getErr: &meta.NoKindMatchError{GroupKind: testAPIServerGVK.GroupKind(), SearchedVersions: []string{"v1"}},
			}
			r := &NMStateReconciler{Client: cl, APIClient: cl, Log: logr.Discard(), IsOpenShift: true}

			profile, err := r.resolveTLSProfile(context.Background())
			Expect(err).NotTo(HaveOccurred())

			path := filepath.Join(GinkgoT().TempDir(), "tls_profile.json")
			Expect(os.WriteFile(path, []byte(profile.json), 0o600)).To(Succeed())

			tlsOpts, spec, err := cluster.FetchTLSProfileFromFile(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(spec).To(Equal(nmstatetls.TLSProfileSpec{}))

			tlsConf := &tls.Config{}
			tlsOpts(tlsConf)
			// The zero profile resolves to Go's runtime TLS defaults, the
			// same serving behavior as pre-v0.87.0. Empty (or nil) cipher
			// suites and curve preferences mean Go's defaults.
			Expect(tlsConf.MinVersion).To(Equal(uint16(tls.VersionTLS12)))
			Expect(tlsConf.CipherSuites).To(BeEmpty())
			Expect(tlsConf.CurvePreferences).To(BeEmpty())
		})

		It("propagates errors other than no-match", func() {
			boom := errors.New("boom")
			cl := &apiserverGetClient{Client: fake.NewClientBuilder().Build(), getErr: boom}
			r := &NMStateReconciler{Client: cl, APIClient: cl, Log: logr.Discard(), IsOpenShift: true}

			profile, err := r.resolveTLSProfile(context.Background())

			Expect(err).To(MatchError(ContainSubstring("failed fetching TLS profile")))
			Expect(profile).To(BeNil())
		})

		It("propagates not-found errors instead of falling back", func() {
			cl := &apiserverGetClient{
				Client: fake.NewClientBuilder().Build(),
				getErr: apierrors.NewNotFound(schema.GroupResource{Group: "config.openshift.io", Resource: "apiservers"}, "cluster"),
			}
			r := &NMStateReconciler{Client: cl, APIClient: cl, Log: logr.Discard(), IsOpenShift: true}

			profile, err := r.resolveTLSProfile(context.Background())

			Expect(err).To(MatchError(ContainSubstring("failed fetching TLS profile")))
			Expect(profile).To(BeNil())
		})

		It("propagates forbidden errors instead of falling back", func() {
			cl := &apiserverGetClient{
				Client: fake.NewClientBuilder().Build(),
				getErr: apierrors.NewForbidden(
					schema.GroupResource{Group: "config.openshift.io", Resource: "apiservers"},
					"cluster",
					errors.New("no RBAC"),
				),
			}
			r := &NMStateReconciler{Client: cl, APIClient: cl, Log: logr.Discard(), IsOpenShift: true}

			profile, err := r.resolveTLSProfile(context.Background())

			Expect(err).To(MatchError(ContainSubstring("failed fetching TLS profile")))
			Expect(profile).To(BeNil())
		})
	})
})
