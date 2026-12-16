/*
Copyright 2025.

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

package v1alpha1

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	webserversorgv1alpha1 "github.com/web-servers/jws-operator/api/v1alpha1"
)

const (
	testUser = "system:serviceaccount:tenant:editor"
)

// fakeAuthorizer answers SubjectAccessReviews with a canned verdict and keeps
// the reviews it was asked to submit, so a spec can assert both the decision
// the webhook reached and the question it asked. The embedded nil Client
// panics on any other call, which is what we want here: the webhook should
// submit reviews and nothing else.
type fakeAuthorizer struct {
	client.Client

	allowed bool
	denied  bool
	reason  string
	err     error

	reviews []*authorizationv1.SubjectAccessReview
}

func (f *fakeAuthorizer) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	review, ok := obj.(*authorizationv1.SubjectAccessReview)
	Expect(ok).To(BeTrue(), "the webhook should only create SubjectAccessReviews, got %T", obj)

	f.reviews = append(f.reviews, review.DeepCopy())
	if f.err != nil {
		return f.err
	}

	review.Status = authorizationv1.SubjectAccessReviewStatus{
		Allowed: f.allowed,
		Denied:  f.denied,
		Reason:  f.reason,
	}
	return nil
}

// routeRequestContext returns a context carrying an admission request from
// testUser, as the API server hands to the webhook.
func routeRequestContext() context.Context {
	return admission.NewContextWithRequest(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Namespace: testNamespace,
			UserInfo: authenticationv1.UserInfo{
				Username: testUser,
				UID:      "uid-1",
				Groups:   []string{"system:authenticated"},
			},
		},
	})
}

// webServerWithHostname builds a WebServer claiming the given route hostname.
// The application name doubles as the object name so that each spec gets its
// own entry in the webhook's application name registry.
func webServerWithHostname(appName, routeHostname string) *webserversorgv1alpha1.WebServer {
	return &webserversorgv1alpha1.WebServer{
		ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: testNamespace},
		Spec: webserversorgv1alpha1.WebServerSpec{
			ApplicationName: appName,
			TLSConfig: webserversorgv1alpha1.TLSConfig{
				RouteHostname: routeHostname,
			},
		},
	}
}

var _ = Describe("WebServer Webhook RouteHostname", func() {
	var (
		authorizer *fakeAuthorizer
		validator  WebServerCustomValidator
		ctx        context.Context
	)

	BeforeEach(func() {
		authorizer = &fakeAuthorizer{allowed: true}
		validator = WebServerCustomValidator{Client: authorizer, IsOpenShift: true}
		ctx = routeRequestContext()
	})

	Describe("customRouteHost", func() {
		It("claims nothing for the values that ask for a generated hostname", func() {
			// The values for which the controller leaves route.spec.host
			// unset, so that there is nothing to authorize.
			Expect(customRouteHost("")).To(BeEmpty())
			Expect(customRouteHost("NONE")).To(BeEmpty())
			Expect(customRouteHost("tls")).To(BeEmpty())
			Expect(customRouteHost("tls:")).To(BeEmpty())
		})

		It("reports the host the controller would stamp into the Route", func() {
			Expect(customRouteHost("payments.internal.example.com")).
				To(Equal("payments.internal.example.com"))
			// generateSecureRoute drops the "tls:" prefix.
			Expect(customRouteHost("tls:payments.internal.example.com")).
				To(Equal("payments.internal.example.com"))
		})
	})

	Context("When a WebServer claims a custom route hostname", func() {
		It("is rejected when the requester may not create routes/custom-host", func() {
			authorizer.allowed = false
			authorizer.reason = "no RBAC policy matched"

			obj := webServerWithHostname("squat-app", "payments.internal.example.com")
			_, err := validator.ValidateCreate(ctx, obj)

			Expect(err).To(HaveOccurred(), "a tenant must not be able to claim an arbitrary hostname")
			Expect(err.Error()).To(ContainSubstring("routes/custom-host"))
			Expect(err.Error()).To(ContainSubstring("payments.internal.example.com"))
			Expect(err.Error()).To(ContainSubstring(testUser))
		})

		It("is rejected when the review comes back explicitly denied", func() {
			// An allowed review that is also denied must fail closed.
			authorizer.allowed = true
			authorizer.denied = true

			obj := webServerWithHostname("denied-app", "payments.internal.example.com")
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
		})

		It("is admitted when the requester may create routes/custom-host", func() {
			obj := webServerWithHostname("entitled-app", "payments.internal.example.com")
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred(),
				"a user holding the permission must still be able to set a hostname")
		})

		It("asks about the hostname in the WebServer's own namespace, as the requester", func() {
			obj := webServerWithHostname("attributes-app", "payments.internal.example.com")
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			Expect(authorizer.reviews).To(HaveLen(1))
			spec := authorizer.reviews[0].Spec
			Expect(spec.User).To(Equal(testUser))
			Expect(spec.UID).To(Equal("uid-1"))
			Expect(spec.Groups).To(ContainElement("system:authenticated"))
			Expect(spec.ResourceAttributes).NotTo(BeNil())
			Expect(spec.ResourceAttributes.Namespace).To(Equal(testNamespace))
			Expect(spec.ResourceAttributes.Verb).To(Equal("create"))
			Expect(spec.ResourceAttributes.Group).To(Equal("route.openshift.io"))
			Expect(spec.ResourceAttributes.Resource).To(Equal("routes"))
			Expect(spec.ResourceAttributes.Subresource).To(Equal("custom-host"))
		})

		It("gates the tls: passthrough hostname the same way", func() {
			// generateSecureRoute copies the value after the prefix into
			// spec.host, so that path needs the same permission.
			authorizer.allowed = false

			obj := webServerWithHostname("tls-squat-app", "tls:payments.internal.example.com")
			_, err := validator.ValidateCreate(ctx, obj)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("payments.internal.example.com"))
			Expect(err.Error()).NotTo(ContainSubstring("tls:"),
				"the error should name the host, not the raw field")
		})
	})

	Context("When a WebServer claims no custom route hostname", func() {
		It("is admitted without a review when the field is empty", func() {
			authorizer.allowed = false

			obj := webServerWithHostname("generated-app", "")
			_, err := validator.ValidateCreate(ctx, obj)

			Expect(err).NotTo(HaveOccurred(), "the generated hostname needs no permission")
			Expect(authorizer.reviews).To(BeEmpty(), "no SubjectAccessReview should be submitted")
		})

		It("is admitted without a review when the field is NONE", func() {
			authorizer.allowed = false

			obj := webServerWithHostname("noroute-app", "NONE")
			_, err := validator.ValidateCreate(ctx, obj)

			Expect(err).NotTo(HaveOccurred(), "NONE creates no Route at all")
			Expect(authorizer.reviews).To(BeEmpty())
		})
	})

	Context("When the gate does not apply", func() {
		It("is skipped off OpenShift, where Routes do not exist", func() {
			validator.IsOpenShift = false
			authorizer.allowed = false

			obj := webServerWithHostname("route-kubernetes-app", "payments.internal.example.com")
			_, err := validator.ValidateCreate(ctx, obj)

			Expect(err).NotTo(HaveOccurred())
			Expect(authorizer.reviews).To(BeEmpty())
		})
	})

	Context("When a WebServer is updated", func() {
		It("does not re-authorize a hostname that did not change", func() {
			authorizer.allowed = false

			oldObj := webServerWithHostname("stable-app", "payments.internal.example.com")
			obj := webServerWithHostname("stable-app", "payments.internal.example.com")
			obj.Spec.Replicas = 3

			_, err := validator.ValidateUpdate(ctx, oldObj, obj)

			Expect(err).NotTo(HaveOccurred(), "an unrelated edit must not need the permission again")
			Expect(authorizer.reviews).To(BeEmpty())
		})

		It("authorizes a hostname that changed", func() {
			authorizer.allowed = false

			oldObj := webServerWithHostname("moving-app", "")
			obj := webServerWithHostname("moving-app", "payments.internal.example.com")

			_, err := validator.ValidateUpdate(ctx, oldObj, obj)

			Expect(err).To(HaveOccurred(), "a tenant must not reach a hostname by update either")
			Expect(authorizer.reviews).To(HaveLen(1))
		})
	})

	Context("When the request cannot be authorized", func() {
		It("fails closed when the admission request is missing", func() {
			obj := webServerWithHostname("norequest-app", "payments.internal.example.com")

			_, err := validator.ValidateCreate(context.Background(), obj)

			Expect(err).To(HaveOccurred(), "without the requester's identity the gate must not admit")
			Expect(authorizer.reviews).To(BeEmpty())
		})

		It("fails closed when no client is configured", func() {
			validator.Client = nil

			obj := webServerWithHostname("noclient-app", "payments.internal.example.com")
			_, err := validator.ValidateCreate(ctx, obj)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("no API client configured"))
		})

		It("fails closed when the review cannot be submitted", func() {
			authorizer.err = errors.New("apiserver unavailable")

			obj := webServerWithHostname("apierror-app", "payments.internal.example.com")
			_, err := validator.ValidateCreate(ctx, obj)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("apiserver unavailable"))
		})
	})
})
