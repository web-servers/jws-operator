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

package e2e

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	webserversv1alpha1 "github.com/web-servers/jws-operator/api/v1alpha1"
	"github.com/web-servers/jws-operator/test/utils"
	kbappsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// spec.securityContext used to be copied verbatim onto the application
// container, so anyone able to create a WebServer could have the operator ask
// for a privileged, root, capability-carrying container on their behalf. The
// webhook now refuses those settings and the controller drops them. These tests
// check both on a live cluster, and that a security context which only tightens
// the container is still honoured and still runs.
var _ = Describe("WebServerControllerTest", Ordered, func() {
	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(time.Second)

	Context("SecurityContextTest", Ordered, func() {
		ctx := context.Background()

		const (
			hardenedName = "security-context-hardened"
			testURI      = "/health"
		)

		boolPtr := func(value bool) *bool {
			return &value
		}

		int64Ptr := func(value int64) *int64 {
			return &value
		}

		// webServerWithSecurityContext builds a WebServer deploying the image the
		// suite tests with, carrying the given container security context.
		webServerWithSecurityContext := func(name string, securityContext *corev1.SecurityContext) *webserversv1alpha1.WebServer {
			return &webserversv1alpha1.WebServer{
				TypeMeta: metav1.TypeMeta{
					Kind:       "WebServer",
					APIVersion: "web.servers.org/v1alpha1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: namespace,
				},
				Spec: webserversv1alpha1.WebServerSpec{
					ApplicationName: name,
					Replicas:        1,
					SecurityContext: securityContext,
					WebImage: &webserversv1alpha1.WebImageSpec{
						ApplicationImage: testImg,
					},
				},
			}
		}

		// expectRejected creates the WebServer and expects admission to refuse it
		// without leaving a Deployment behind.
		expectRejected := func(webServer *webserversv1alpha1.WebServer, reason string) {
			err := k8sClient.Create(ctx, webServer)
			Expect(err).To(HaveOccurred(), "the WebServer should have been rejected")
			Expect(err.Error()).To(ContainSubstring("spec.securityContext"))
			Expect(err.Error()).To(ContainSubstring(reason))

			Consistently(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: webServer.Name, Namespace: namespace}, &kbappsv1.Deployment{})
				return apierrors.IsNotFound(err)
			}, "15s", "3s").Should(BeTrue(), "a Deployment appeared for a WebServer that was rejected")
		}

		It("PrivilegedContainerIsRejected", func() {
			expectRejected(webServerWithSecurityContext("security-context-privileged", &corev1.SecurityContext{
				Privileged: boolPtr(true),
			}), "privileged")
		})

		It("PrivilegeEscalationIsRejected", func() {
			expectRejected(webServerWithSecurityContext("security-context-escalation", &corev1.SecurityContext{
				AllowPrivilegeEscalation: boolPtr(true),
			}), "allowPrivilegeEscalation")
		})

		It("AddedCapabilitiesAreRejected", func() {
			expectRejected(webServerWithSecurityContext("security-context-capabilities", &corev1.SecurityContext{
				Capabilities: &corev1.Capabilities{
					Add: []corev1.Capability{"SYS_ADMIN"},
				},
			}), "capabilities.add")
		})

		It("RootContainerIsRejected", func() {
			expectRejected(webServerWithSecurityContext("security-context-root", &corev1.SecurityContext{
				RunAsUser: int64Ptr(0),
			}), "runAsUser")
		})

		Context("WhenTheSecurityContextOnlyTightensTheContainer", Ordered, func() {
			webserver := webServerWithSecurityContext(hardenedName, &corev1.SecurityContext{
				AllowPrivilegeEscalation: boolPtr(false),
				RunAsNonRoot:             boolPtr(true),
				Capabilities: &corev1.Capabilities{
					Drop: []corev1.Capability{"ALL"},
				},
			})

			BeforeAll(func() {
				createWebServer(webserver)
			})

			AfterAll(func() {
				deleteWebServer(webserver)
			})

			It("TheApplicationRuns", func() {
				_, err := utils.WebServerRouteTest(k8sClient, ctx, thetest, webserver, testURI, false, nil, false)
				Expect(err).Should(Succeed())
			})

			It("TheContainerCarriesAHardenedSecurityContext", func() {
				deployment := &kbappsv1.Deployment{}
				Eventually(func() bool {
					return k8sClient.Get(ctx, types.NamespacedName{Name: hardenedName, Namespace: namespace}, deployment) == nil
				}, "2m", "1s").Should(BeTrue(), "the operator never created the Deployment")

				securityContext := deployment.Spec.Template.Spec.Containers[0].SecurityContext
				Expect(securityContext).NotTo(BeNil())
				// Forced by the operator, whatever the WebServer says.
				Expect(securityContext.Privileged).To(HaveValue(BeFalse()))
				Expect(securityContext.AllowPrivilegeEscalation).To(HaveValue(BeFalse()))
				Expect(securityContext.RunAsNonRoot).To(HaveValue(BeTrue()))
				Expect(securityContext.Capabilities.Add).To(BeEmpty())
				Expect(securityContext.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
			})
		})
	})
})
