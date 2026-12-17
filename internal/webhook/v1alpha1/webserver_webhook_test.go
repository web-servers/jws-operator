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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	webserversorgv1alpha1 "github.com/web-servers/jws-operator/api/v1alpha1"
)

// sarRecorder captures the SubjectAccessReviews a validator submits and answers
// them with a fixed verdict, standing in for the API server's authorizer.
type sarRecorder struct {
	allowed  bool
	reviews  []*authorizationv1.SubjectAccessReview
	numCalls int
}

func (s *sarRecorder) client() client.Client {
	return fake.NewClientBuilder().
		WithScheme(clientgoscheme.Scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
				review, ok := obj.(*authorizationv1.SubjectAccessReview)
				if !ok {
					return nil
				}
				s.numCalls++
				s.reviews = append(s.reviews, review.DeepCopy())
				review.Status = authorizationv1.SubjectAccessReviewStatus{Allowed: s.allowed}
				return nil
			},
		}).
		Build()
}

// testNamespace is the namespace the simulated tenant requests come from.
const testNamespace = "tenant"

// requestContext builds the context a validating webhook sees for a request
// made by the given user.
func requestContext(username string) context.Context {
	return admission.NewContextWithRequest(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Namespace: testNamespace,
			UserInfo: authenticationv1.UserInfo{
				Username: username,
				Groups:   []string{"system:authenticated"},
			},
		},
	})
}

// newWebServer builds a WebServer deploying the given image stream. An empty
// image stream namespace leaves spec.webImageStream unset, as the WebImage
// deployment method does.
func newWebServer(appName, imageStreamNamespace, imageStreamName string) *webserversorgv1alpha1.WebServer {
	webserver := &webserversorgv1alpha1.WebServer{
		ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: testNamespace},
		Spec: webserversorgv1alpha1.WebServerSpec{
			ApplicationName: appName,
		},
	}

	if imageStreamNamespace != "" || imageStreamName != "" {
		webserver.Spec.WebImageStream = &webserversorgv1alpha1.WebImageStreamSpec{
			ImageStreamName:      imageStreamName,
			ImageStreamNamespace: imageStreamNamespace,
		}
	}

	return webserver
}

func boolPtr(value bool) *bool {
	return &value
}

func int64Ptr(value int64) *int64 {
	return &value
}

// newWebServerWithSecurityContext builds a WebServer carrying the given
// container security context. The application name doubles as the object name,
// so that each spec gets its own entry in the webhook's application name
// registry.
func newWebServerWithSecurityContext(appName string, securityContext *corev1.SecurityContext) *webserversorgv1alpha1.WebServer {
	return &webserversorgv1alpha1.WebServer{
		ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: testNamespace},
		Spec: webserversorgv1alpha1.WebServerSpec{
			ApplicationName: appName,
			SecurityContext: securityContext,
		},
	}
}

var _ = Describe("WebServer Webhook", func() {
	var (
		obj       *webserversorgv1alpha1.WebServer
		oldObj    *webserversorgv1alpha1.WebServer
		validator WebServerCustomValidator
		ctx       context.Context
	)

	BeforeEach(func() {
		obj = &webserversorgv1alpha1.WebServer{}
		oldObj = &webserversorgv1alpha1.WebServer{}
		validator = WebServerCustomValidator{}
		ctx = context.Background()
		Expect(validator).NotTo(BeNil(), "Expected validator to be initialized")
		Expect(oldObj).NotTo(BeNil(), "Expected oldObj to be initialized")
		Expect(obj).NotTo(BeNil(), "Expected obj to be initialized")
	})

	Context("When a WebServer points at an image stream of another namespace", func() {
		It("Should deny creation when the user cannot read that image stream", func() {
			recorder := &sarRecorder{allowed: false}
			validator = WebServerCustomValidator{Client: recorder.client(), IsOpenShift: true}

			obj = newWebServer("peeper", "other-team", "private-app")

			_, err := validator.ValidateCreate(requestContext("alice"), obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("imagestreams"))
			Expect(err.Error()).To(ContainSubstring("other-team"))
			Expect(err.Error()).To(ContainSubstring("private-app"))

			Expect(recorder.numCalls).To(Equal(1))
			attributes := recorder.reviews[0].Spec.ResourceAttributes
			Expect(recorder.reviews[0].Spec.User).To(Equal("alice"))
			Expect(recorder.reviews[0].Spec.Groups).To(ContainElement("system:authenticated"))
			Expect(attributes.Namespace).To(Equal("other-team"))
			Expect(attributes.Verb).To(Equal("get"))
			Expect(attributes.Group).To(Equal("image.openshift.io"))
			Expect(attributes.Resource).To(Equal("imagestreams"))
			Expect(attributes.Name).To(Equal("private-app"))
		})

		It("Should admit creation when the user can read that image stream", func() {
			recorder := &sarRecorder{allowed: true}
			validator = WebServerCustomValidator{Client: recorder.client(), IsOpenShift: true}

			// The "openshift" namespace holds the shared streams every
			// authenticated user is allowed to read.
			obj = newWebServer("shared", "openshift", "jboss-webserver60-openjdk17-tomcat10-openshift-rhel9")

			_, err := validator.ValidateCreate(requestContext("admin"), obj)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.numCalls).To(Equal(1))
		})

		It("Should fail closed when the admission request is missing", func() {
			recorder := &sarRecorder{allowed: true}
			validator = WebServerCustomValidator{Client: recorder.client(), IsOpenShift: true}

			obj = newWebServer("no-request", "other-team", "private-app")

			_, err := validator.ValidateCreate(context.Background(), obj)
			Expect(err).To(HaveOccurred())
			Expect(recorder.numCalls).To(BeZero())
		})

		It("Should fail closed when no API client is configured", func() {
			validator = WebServerCustomValidator{IsOpenShift: true}

			obj = newWebServer("no-client", "other-team", "private-app")

			_, err := validator.ValidateCreate(requestContext("alice"), obj)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("When a WebServer does not reach outside its own namespace", func() {
		It("Should admit an image stream of its own namespace the user can read", func() {
			recorder := &sarRecorder{allowed: true}
			validator = WebServerCustomValidator{Client: recorder.client(), IsOpenShift: true}

			obj = newWebServer("local", testNamespace, "my-app")

			_, err := validator.ValidateCreate(requestContext("alice"), obj)
			Expect(err).NotTo(HaveOccurred())

			// Creating a WebServer in a namespace does not by itself carry the
			// permission to read the ImageStreams in it, so the reference is
			// reviewed here too.
			Expect(recorder.numCalls).To(Equal(1))
			Expect(recorder.reviews[0].Spec.ResourceAttributes.Namespace).To(Equal(testNamespace))
		})

		It("Should deny an image stream of its own namespace the user cannot read", func() {
			recorder := &sarRecorder{allowed: false}
			validator = WebServerCustomValidator{Client: recorder.client(), IsOpenShift: true}

			obj = newWebServer("local-denied", testNamespace, "my-app")

			_, err := validator.ValidateCreate(requestContext("alice"), obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("imagestreams"))
			Expect(recorder.numCalls).To(Equal(1))
		})

		It("Should review an empty image stream namespace as the WebServer's own", func() {
			recorder := &sarRecorder{allowed: true}
			validator = WebServerCustomValidator{Client: recorder.client(), IsOpenShift: true}

			obj = newWebServer("implicit", "", "my-app")

			_, err := validator.ValidateCreate(requestContext("alice"), obj)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.numCalls).To(Equal(1))

			// Asking about the empty namespace would ask about every namespace
			// at once, which no namespace-scoped role answers to: the tenant
			// would be refused the stream the controller resolves to its own.
			Expect(recorder.reviews[0].Spec.ResourceAttributes.Namespace).To(Equal(testNamespace))
		})

		It("Should not consult the authorizer when no image stream is used at all", func() {
			recorder := &sarRecorder{allowed: false}
			validator = WebServerCustomValidator{Client: recorder.client(), IsOpenShift: true}

			obj = newWebServer("web-image", "", "")
			obj.Spec.WebImage = &webserversorgv1alpha1.WebImageSpec{
				ApplicationImage: "quay.io/example/app:latest",
			}

			_, err := validator.ValidateCreate(requestContext("alice"), obj)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.numCalls).To(BeZero())
		})

		It("Should not consult the authorizer outside OpenShift, where image streams do not exist", func() {
			recorder := &sarRecorder{allowed: false}
			validator = WebServerCustomValidator{Client: recorder.client(), IsOpenShift: false}

			obj = newWebServer("kubernetes-app", "other-team", "private-app")

			_, err := validator.ValidateCreate(requestContext("alice"), obj)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.numCalls).To(BeZero())
		})
	})

	Context("When updating a WebServer under Validating Webhook", func() {
		It("Should leave an already authorized image stream alone", func() {
			recorder := &sarRecorder{allowed: false}
			validator = WebServerCustomValidator{Client: recorder.client(), IsOpenShift: true}

			oldObj = newWebServer("unchanged", "openshift", "shared-app")
			obj = newWebServer("unchanged", "openshift", "shared-app")
			obj.Spec.Replicas = 2

			_, err := validator.ValidateUpdate(requestContext("alice"), oldObj, obj)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.numCalls).To(BeZero())
		})

		It("Should deny an unauthorized user switching to another namespace", func() {
			recorder := &sarRecorder{allowed: false}
			validator = WebServerCustomValidator{Client: recorder.client(), IsOpenShift: true}

			oldObj = newWebServer("moved", testNamespace, "my-app")
			obj = newWebServer("moved", "other-team", "private-app")

			_, err := validator.ValidateUpdate(requestContext("alice"), oldObj, obj)
			Expect(err).To(HaveOccurred())
			Expect(recorder.numCalls).To(Equal(1))
		})

		It("Should deny an unauthorized user switching to another stream of the same namespace", func() {
			recorder := &sarRecorder{allowed: false}
			validator = WebServerCustomValidator{Client: recorder.client(), IsOpenShift: true}

			oldObj = newWebServer("renamed", "other-team", "allowed-app")
			obj = newWebServer("renamed", "other-team", "private-app")

			_, err := validator.ValidateUpdate(requestContext("alice"), oldObj, obj)
			Expect(err).To(HaveOccurred())
			Expect(recorder.numCalls).To(Equal(1))
			Expect(recorder.reviews[0].Spec.ResourceAttributes.Name).To(Equal("private-app"))
		})

		It("Should admit coming back to the WebServer's own namespace", func() {
			recorder := &sarRecorder{allowed: true}
			validator = WebServerCustomValidator{Client: recorder.client(), IsOpenShift: true}

			oldObj = newWebServer("returned", "other-team", "private-app")
			obj = newWebServer("returned", testNamespace, "my-app")

			_, err := validator.ValidateUpdate(requestContext("alice"), oldObj, obj)
			Expect(err).NotTo(HaveOccurred())

			// The reference changed, so it is reviewed again - against the
			// namespace it moved to.
			Expect(recorder.numCalls).To(Equal(1))
			Expect(recorder.reviews[0].Spec.ResourceAttributes.Namespace).To(Equal(testNamespace))
		})
	})

	Context("When a WebServer asks for a privileged application container", func() {
		It("Should deny creation of a privileged container", func() {
			obj = newWebServerWithSecurityContext("privileged-app", &corev1.SecurityContext{
				Privileged: boolPtr(true),
			})

			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.securityContext"))
			Expect(err.Error()).To(ContainSubstring("privileged"))
		})

		It("Should deny allowing privilege escalation", func() {
			obj = newWebServerWithSecurityContext("escalating-app", &corev1.SecurityContext{
				AllowPrivilegeEscalation: boolPtr(true),
			})

			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("allowPrivilegeEscalation"))
		})

		It("Should deny added capabilities", func() {
			obj = newWebServerWithSecurityContext("capable-app", &corev1.SecurityContext{
				Capabilities: &corev1.Capabilities{
					Add: []corev1.Capability{"SYS_ADMIN"},
				},
			})

			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("capabilities.add"))
			Expect(err.Error()).To(ContainSubstring("SYS_ADMIN"))
		})

		It("Should deny running as root", func() {
			obj = newWebServerWithSecurityContext("root-app", &corev1.SecurityContext{
				RunAsNonRoot: boolPtr(false),
				RunAsUser:    int64Ptr(0),
			})

			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("runAsNonRoot"))
			Expect(err.Error()).To(ContainSubstring("runAsUser"))
		})

		It("Should deny an unmasked /proc and an unconfined seccomp profile", func() {
			unmasked := corev1.UnmaskedProcMount
			obj = newWebServerWithSecurityContext("unmasked-app", &corev1.SecurityContext{
				ProcMount:      &unmasked,
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined},
			})

			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("procMount"))
			Expect(err.Error()).To(ContainSubstring("seccompProfile"))
		})

		It("Should deny custom SELinux options and an unconfined AppArmor profile", func() {
			obj = newWebServerWithSecurityContext("selinux-apparmor-app", &corev1.SecurityContext{
				SELinuxOptions:  &corev1.SELinuxOptions{Type: "spc_t"},
				AppArmorProfile: &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined},
			})

			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("seLinuxOptions"))
			Expect(err.Error()).To(ContainSubstring("appArmorProfile"))
		})

		It("Should deny adding a privileged container by update", func() {
			oldObj = newWebServerWithSecurityContext("promoted-app", nil)
			obj = newWebServerWithSecurityContext("promoted-app", &corev1.SecurityContext{
				Privileged: boolPtr(true),
			})

			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("privileged"))
		})
	})

	Context("When a WebServer only tightens its application container", func() {
		It("Should admit a security context that takes privileges away", func() {
			obj = newWebServerWithSecurityContext("hardened-app", &corev1.SecurityContext{
				Privileged:               boolPtr(false),
				AllowPrivilegeEscalation: boolPtr(false),
				RunAsNonRoot:             boolPtr(true),
				RunAsUser:                int64Ptr(1001),
				ReadOnlyRootFilesystem:   boolPtr(true),
				Capabilities: &corev1.Capabilities{
					Drop: []corev1.Capability{"ALL"},
				},
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			})

			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("Should admit a WebServer with no security context at all", func() {
			obj = newWebServerWithSecurityContext("default-app", nil)

			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
