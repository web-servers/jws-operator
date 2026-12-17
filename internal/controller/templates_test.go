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

package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"

	webserversorgv1alpha1 "github.com/web-servers/jws-operator/api/v1alpha1"
)

func boolPtr(value bool) *bool {
	return &value
}

func int64Ptr(value int64) *int64 {
	return &value
}

var _ = Describe("WebServer templates", func() {
	Context("When the WebServer brings its own container security context", func() {
		It("Should refuse to run the container privileged", func() {
			securityContext := generateSecurityContext(&corev1.SecurityContext{
				Privileged:               boolPtr(true),
				AllowPrivilegeEscalation: boolPtr(true),
			})

			Expect(securityContext.Privileged).To(HaveValue(BeFalse()))
			Expect(securityContext.AllowPrivilegeEscalation).To(HaveValue(BeFalse()))
		})

		It("Should drop every capability, including the ones the CR adds", func() {
			securityContext := generateSecurityContext(&corev1.SecurityContext{
				Capabilities: &corev1.Capabilities{
					Add: []corev1.Capability{"SYS_ADMIN", "NET_RAW"},
				},
			})

			Expect(securityContext.Capabilities.Add).To(BeEmpty())
			Expect(securityContext.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
		})

		It("Should refuse to run the container as root", func() {
			securityContext := generateSecurityContext(&corev1.SecurityContext{
				RunAsNonRoot: boolPtr(false),
				RunAsUser:    int64Ptr(0),
			})

			Expect(securityContext.RunAsNonRoot).To(HaveValue(BeTrue()))
			Expect(securityContext.RunAsUser).To(BeNil())
		})

		It("Should refuse an unmasked /proc and an unconfined seccomp profile", func() {
			unmasked := corev1.UnmaskedProcMount
			securityContext := generateSecurityContext(&corev1.SecurityContext{
				ProcMount:      &unmasked,
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined},
			})

			Expect(securityContext.ProcMount).To(BeNil())
			Expect(securityContext.SeccompProfile).To(BeNil())
		})

		It("Should refuse custom SELinux options and an unconfined AppArmor profile", func() {
			securityContext := generateSecurityContext(&corev1.SecurityContext{
				SELinuxOptions:  &corev1.SELinuxOptions{Type: "spc_t"},
				AppArmorProfile: &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined},
			})

			Expect(securityContext.SELinuxOptions).To(BeNil())
			Expect(securityContext.AppArmorProfile).To(BeNil())
		})

		It("Should keep the settings that only tighten the container", func() {
			localhostProfile := "profiles/webserver.json"
			securityContext := generateSecurityContext(&corev1.SecurityContext{
				RunAsUser:              int64Ptr(1001),
				RunAsGroup:             int64Ptr(0),
				ReadOnlyRootFilesystem: boolPtr(true),
				SeccompProfile: &corev1.SeccompProfile{
					Type:             corev1.SeccompProfileTypeLocalhost,
					LocalhostProfile: &localhostProfile,
				},
			})

			Expect(securityContext.RunAsUser).To(HaveValue(Equal(int64(1001))))
			Expect(securityContext.RunAsGroup).To(HaveValue(Equal(int64(0))))
			Expect(securityContext.ReadOnlyRootFilesystem).To(HaveValue(BeTrue()))
			Expect(securityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeLocalhost))
		})

		It("Should not modify the WebServer's own copy of the security context", func() {
			given := &corev1.SecurityContext{Privileged: boolPtr(true)}

			generateSecurityContext(given)

			Expect(given.Privileged).To(HaveValue(BeTrue()), "the CR should be left as the user wrote it")
		})
	})

	Context("When the WebServer brings no container security context", func() {
		It("Should use the hardened default", func() {
			securityContext := generateSecurityContext(nil)

			Expect(securityContext.AllowPrivilegeEscalation).To(HaveValue(BeFalse()))
			Expect(securityContext.RunAsNonRoot).To(HaveValue(BeTrue()))
			Expect(securityContext.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
		})
	})

	Context("When building the application war in a build pod", func() {
		webServer := func() *webserversorgv1alpha1.WebServer {
			return &webserversorgv1alpha1.WebServer{
				ObjectMeta: metav1.ObjectMeta{Name: "build-pod", Namespace: "mm-test"},
				Spec: webserversorgv1alpha1.WebServerSpec{
					ApplicationName: "build-pod",
					WebImage: &webserversorgv1alpha1.WebImageSpec{
						ApplicationImage: "quay.io/example/app:latest",
						WebApp: &webserversorgv1alpha1.WebAppSpec{
							Name:                     "app",
							SourceRepositoryURL:      "https://github.com/web-servers/demo-webapp",
							WebAppWarImage:           "quay.io/example/war:latest",
							WebAppWarImagePushSecret: "push-secret",
							Builder: &webserversorgv1alpha1.BuilderSpec{
								Image:                  "quay.io/example/builder:latest",
								ApplicationBuildScript: "echo build",
							},
						},
					},
				},
			}
		}

		It("Should not run the build container privileged outside OpenShift", func() {
			reconciler := &WebServerReconciler{Scheme: scheme.Scheme, isOpenShift: false}

			pod := reconciler.generateBuildPod(webServer())

			securityContext := pod.Spec.Containers[0].SecurityContext
			Expect(securityContext.Privileged).To(BeNil())
			Expect(securityContext.AllowPrivilegeEscalation).To(HaveValue(BeFalse()))
			Expect(securityContext.RunAsNonRoot).To(HaveValue(BeTrue()))
			Expect(securityContext.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
		})

		It("Should keep running the build container as the image user on OpenShift", func() {
			reconciler := &WebServerReconciler{Scheme: scheme.Scheme, isOpenShift: true}

			pod := reconciler.generateBuildPod(webServer())

			securityContext := pod.Spec.Containers[0].SecurityContext
			Expect(securityContext.Privileged).To(BeNil())
			Expect(securityContext.RunAsUser).To(HaveValue(Equal(int64(1000))))
			Expect(pod.Spec.ServiceAccountName).To(Equal("builder"))
		})
	})
})
