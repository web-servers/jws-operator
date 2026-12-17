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
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	imagev1 "github.com/openshift/api/image/v1"
	webserversv1alpha1 "github.com/web-servers/jws-operator/api/v1alpha1"
	"github.com/web-servers/jws-operator/internal/controller"
	kbappsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The operator holds "get" on imagestreams cluster wide, a reach the
// namespace-scoped edit and admin roles do not have, and it resolves
// spec.webImageStream.imageStreamNamespace/imageStreamName with that identity:
// the resolved image is deployed as the application image and used as the s2i
// build "from". These tests check on a live cluster that a user who cannot read
// an ImageStream of another namespace cannot have the operator read it for
// them, and that the references a user is entitled to still work.
//
// Both identities are ServiceAccounts the test impersonates, so the suite's own
// kubeconfig needs permission to impersonate users (cluster-admin has it) and
// to create a second namespace.
var _ = Describe("WebServerControllerTest", Ordered, func() {
	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(time.Second)

	Context("ImageStreamNamespaceAuthorizationTest", Ordered, func() {
		const (
			tenantSAName     = "is-authz-tenant"
			privilegedSAName = "is-authz-privileged"
			noStreamsSAName  = "is-authz-no-streams"

			privateImageStreamName = "is-authz-private"
			localImageStreamName   = "is-authz-local"

			localAppName             = "is-authz-local-app"
			privilegedAppName        = "is-authz-privileged-app"
			sharedToLocalAppName     = "is-authz-shared-to-local-app"
			localToPrivateAppName    = "is-authz-local-to-private-app"
			implicitNamespaceAppName = "is-authz-implicit-app"
			noStreamsAppName         = "is-authz-no-streams-app"
		)

		var (
			onOpenShift      bool
			tenantClient     client.Client
			privilegedClient client.Client
			noStreamsClient  client.Client

			// privateNamespace stands for another team's namespace: it holds an
			// ImageStream that the tenant is not entitled to read.
			privateNamespace string

			createdWebServers []*webserversv1alpha1.WebServer
		)

		// webServerFromImageStream builds a minimal WebServer deploying the given
		// ImageStream.
		webServerFromImageStream := func(name, imageStreamNamespace, imageStreamName string) *webserversv1alpha1.WebServer {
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
					WebImageStream: &webserversv1alpha1.WebImageStreamSpec{
						ImageStreamName:      imageStreamName,
						ImageStreamNamespace: imageStreamNamespace,
					},
				},
			}
		}

		// impersonatingClient returns a client acting as the given ServiceAccount.
		impersonatingClient := func(serviceAccount string) client.Client {
			impersonated := rest.CopyConfig(cfg)
			// BeforeSuite points cfg at the core API group for its RESTClient;
			// clear that so controller-runtime can route every group itself.
			impersonated.GroupVersion = nil
			impersonated.APIPath = ""
			impersonated.NegotiatedSerializer = nil
			impersonated.Impersonate = rest.ImpersonationConfig{
				UserName: fmt.Sprintf("system:serviceaccount:%s:%s", namespace, serviceAccount),
				Groups: []string{
					"system:authenticated",
					"system:serviceaccounts",
					"system:serviceaccounts:" + namespace,
				},
			}

			impersonatingClient, err := client.New(impersonated, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred(), "could not build a client impersonating %s", serviceAccount)
			return impersonatingClient
		}

		// grantRole creates a Role with the given rules in the given namespace and
		// binds it to the ServiceAccount, which lives in the test namespace.
		grantRole := func(roleNamespace, serviceAccount string, rules []rbacv1.PolicyRule) {
			Expect(k8sClient.Create(ctx, &rbacv1.Role{
				ObjectMeta: metav1.ObjectMeta{Name: serviceAccount, Namespace: roleNamespace},
				Rules:      rules,
			})).Should(Succeed(), "could not create the %s Role in %s", serviceAccount, roleNamespace)

			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: serviceAccount, Namespace: roleNamespace},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "Role",
					Name:     serviceAccount,
				},
				Subjects: []rbacv1.Subject{{
					Kind:      rbacv1.ServiceAccountKind,
					Name:      serviceAccount,
					Namespace: namespace,
				}},
			})).Should(Succeed(), "could not create the %s RoleBinding in %s", serviceAccount, roleNamespace)
		}

		// imageStreamIn builds an ImageStream tracking the image the suite tests with.
		imageStreamIn := func(imageStreamNamespace, name string) *imagev1.ImageStream {
			return &imagev1.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: imageStreamNamespace},
				Spec: imagev1.ImageStreamSpec{
					Tags: []imagev1.TagReference{{
						Name: "latest",
						From: &corev1.ObjectReference{
							Kind: "DockerImage",
							Name: testImg,
						},
					}},
				},
			}
		}

		// webServerRules mimics what namespace-scoped edit gets for this operator:
		// full control of WebServers and of ImageStreams, but only in the tenant's
		// own namespace.
		webServerRules := []rbacv1.PolicyRule{
			{
				APIGroups: []string{"web.servers.org"},
				Resources: []string{"webservers"},
				Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
			},
			{
				APIGroups: []string{"image.openshift.io"},
				Resources: []string{"imagestreams"},
				Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
			},
		}

		BeforeAll(func() {
			onOpenShift = controller.IsOpenShift(cfg)
			if !onOpenShift {
				Skip("ImageStream authorization tests only run on OpenShift")
			}

			privateNamespace = namespace + "-is-authz-private"

			By("creating another team's namespace with an ImageStream in it")
			Expect(k8sClient.Create(ctx, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: privateNamespace},
			})).Should(Succeed(), "could not create the %s namespace", privateNamespace)

			Expect(k8sClient.Create(ctx, imageStreamIn(privateNamespace, privateImageStreamName))).
				Should(Succeed(), "could not create the private ImageStream")

			By("creating an ImageStream in the tenant's own namespace")
			createImageStream(imageStreamIn(namespace, localImageStreamName))

			By("creating an unprivileged tenant that cannot read the private namespace")
			Expect(k8sClient.Create(ctx, &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: tenantSAName, Namespace: namespace},
			})).Should(Succeed())
			grantRole(namespace, tenantSAName, webServerRules)
			tenantClient = impersonatingClient(tenantSAName)

			By("creating a privileged user that may read ImageStreams of the private namespace")
			Expect(k8sClient.Create(ctx, &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: privilegedSAName, Namespace: namespace},
			})).Should(Succeed())
			grantRole(namespace, privilegedSAName, webServerRules)
			grantRole(privateNamespace, privilegedSAName, []rbacv1.PolicyRule{{
				APIGroups: []string{"image.openshift.io"},
				Resources: []string{"imagestreams"},
				Verbs:     []string{"get", "list", "watch"},
			}})
			privilegedClient = impersonatingClient(privilegedSAName)

			By("creating a user that may create WebServers but read no ImageStream at all")
			Expect(k8sClient.Create(ctx, &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: noStreamsSAName, Namespace: namespace},
			})).Should(Succeed())
			grantRole(namespace, noStreamsSAName, []rbacv1.PolicyRule{{
				APIGroups: []string{"web.servers.org"},
				Resources: []string{"webservers"},
				Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
			}})
			noStreamsClient = impersonatingClient(noStreamsSAName)
		})

		AfterAll(func() {
			if !onOpenShift {
				return
			}

			for _, webServer := range createdWebServers {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, webServer))).Should(Succeed())
			}

			for _, name := range []string{tenantSAName, privilegedSAName, noStreamsSAName} {
				for _, roleNamespace := range []string{namespace, privateNamespace} {
					meta := metav1.ObjectMeta{Name: name, Namespace: roleNamespace}
					Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &rbacv1.RoleBinding{ObjectMeta: meta}))).Should(Succeed())
					Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &rbacv1.Role{ObjectMeta: meta}))).Should(Succeed())
				}
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				}))).Should(Succeed())
			}

			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &imagev1.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Name: localImageStreamName, Namespace: namespace},
			}))).Should(Succeed())

			// Deleting the namespace takes the private ImageStream with it.
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: privateNamespace},
			}))).Should(Succeed())
		})

		// These two specs are the control: they establish that the tenant really
		// cannot read the private ImageStream while the privileged user can, so
		// that a denial below can only come from the ImageStream gate.
		It("ControlTenantCannotReadThePrivateImageStreamDirectly", func() {
			err := tenantClient.Get(ctx, types.NamespacedName{
				Name:      privateImageStreamName,
				Namespace: privateNamespace,
			}, &imagev1.ImageStream{})
			Expect(err).To(HaveOccurred(), "the tenant must not be able to read the private ImageStream")
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected a Forbidden error, got: %v", err)
		})

		It("ControlPrivilegedUserCanReadThePrivateImageStreamDirectly", func() {
			Expect(privilegedClient.Get(ctx, types.NamespacedName{
				Name:      privateImageStreamName,
				Namespace: privateNamespace,
			}, &imagev1.ImageStream{})).Should(Succeed(),
				"the privileged user should be able to read the private ImageStream, otherwise the control above proves nothing")
		})

		It("TenantCannotReferenceImageStreamOfAnotherNamespace", func() {
			webServer := webServerFromImageStream("is-authz-steal", privateNamespace, privateImageStreamName)

			err := tenantClient.Create(ctx, webServer)
			Expect(err).To(HaveOccurred(), "the tenant must not be able to use an ImageStream it cannot read")
			Expect(err.Error()).To(ContainSubstring("imagestreams"))
			Expect(err.Error()).To(ContainSubstring(privateNamespace))
			Expect(err.Error()).To(ContainSubstring(privateImageStreamName))

			By("checking that the operator deployed nothing for the rejected WebServer")
			Consistently(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "is-authz-steal", Namespace: namespace}, &kbappsv1.Deployment{})
				return apierrors.IsNotFound(err)
			}, "15s", "3s").Should(BeTrue(), "a Deployment appeared for a WebServer that was rejected")
		})

		// The gate reviews this reference like any other; it passes because
		// webServerRules grants the tenant "get" on imagestreams in its own
		// namespace, the way namespace-scoped edit does. That grant is what
		// admits this spec, not any exemption for the local namespace.
		It("TenantCanReferenceImageStreamOfItsOwnNamespace", func() {
			webServer := webServerFromImageStream(localAppName, namespace, localImageStreamName)
			Expect(tenantClient.Create(ctx, webServer)).Should(Succeed(),
				"an ImageStream of the tenant's own namespace must still work")
			createdWebServers = append(createdWebServers, webServer)

			By("checking the operator deployed the application")
			Eventually(func() bool {
				return k8sClient.Get(ctx, types.NamespacedName{Name: localAppName, Namespace: namespace}, &kbappsv1.Deployment{}) == nil
			}, "2m", "1s").Should(BeTrue(), "the operator never created the Deployment")
		})

		// Naming no namespace is reviewed as the tenant's own. A review carrying
		// the empty string would ask the authorizer about imagestreams in every
		// namespace instead, which namespace-scoped edit does not hold, and the
		// WebServer would come back refused for a permission its author never
		// asked for. Only a live authorizer can tell the two apart: the unit
		// tests answer their own reviews, so they can show which namespace the
		// webhook asks about but never what the cluster makes of it.
		//
		// The configuration itself is inert - the controller looks the stream up
		// with no namespace, finds nothing and gives up - so this spec pins the
		// admission decision only, and does not wait for a Deployment.
		It("TenantCanCreateAWebServerNamingNoImageStreamNamespace", func() {
			webServer := webServerFromImageStream(implicitNamespaceAppName, "", localImageStreamName)

			Expect(tenantClient.Create(ctx, webServer)).Should(Succeed(),
				"a WebServer naming no ImageStream namespace must not be refused as an authorization failure")
			createdWebServers = append(createdWebServers, webServer)
		})

		// The permission to create a WebServer in a namespace does not carry the
		// permission to read the ImageStreams in it, and the gate no longer
		// assumes it does.
		It("UserWhoCannotReadLocalImageStreamsIsRefused", func() {
			webServer := webServerFromImageStream(noStreamsAppName, namespace, localImageStreamName)

			err := noStreamsClient.Create(ctx, webServer)
			Expect(err).To(HaveOccurred(),
				"a user who cannot read the ImageStreams of its own namespace must not have the operator read one for it")
			Expect(err.Error()).To(ContainSubstring("imagestreams"))
			Expect(err.Error()).To(ContainSubstring(localImageStreamName))

			By("checking that the operator deployed nothing for the rejected WebServer")
			Consistently(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: noStreamsAppName, Namespace: namespace}, &kbappsv1.Deployment{})
				return apierrors.IsNotFound(err)
			}, "15s", "3s").Should(BeTrue(), "a Deployment appeared for a WebServer that was rejected")
		})

		It("TenantCanReferenceSharedImageStreamsOfTheOpenshiftNamespace", func() {
			// Every authenticated user may read the ImageStreams of the shared
			// namespace ("openshift" by default), so the gate lets them through.
			// Admission authorizes the reference, it does not require the stream
			// to exist, so the WebServer is removed again right away.
			webServer := webServerFromImageStream("is-authz-shared", sharedImageStreamNamespace, sharedImageStreamName)

			Expect(tenantClient.Create(ctx, webServer)).Should(Succeed(),
				"the shared streams of the openshift namespace must stay usable by ordinary tenants")
			Expect(client.IgnoreNotFound(tenantClient.Delete(ctx, webServer))).Should(Succeed())
		})

		It("TenantCannotMoveAnAdmittedWebServerToAnotherNamespace", func() {
			By("fetching the WebServer as the tenant")
			webServer := &webserversv1alpha1.WebServer{}
			Expect(tenantClient.Get(ctx, types.NamespacedName{Name: localAppName, Namespace: namespace}, webServer)).
				Should(Succeed())

			webServer.Spec.WebImageStream.ImageStreamNamespace = privateNamespace
			webServer.Spec.WebImageStream.ImageStreamName = privateImageStreamName
			err := tenantClient.Update(ctx, webServer)
			Expect(err).To(HaveOccurred(), "the tenant must not be able to reach into another namespace by update")
			Expect(err.Error()).To(ContainSubstring("imagestreams"))

			By("checking the stored WebServer still points at the tenant's own ImageStream")
			Consistently(func() string {
				stored := &webserversv1alpha1.WebServer{}
				if k8sClient.Get(ctx, types.NamespacedName{Name: localAppName, Namespace: namespace}, stored) != nil {
					return ""
				}
				return stored.Spec.WebImageStream.ImageStreamNamespace
			}, "15s", "3s").Should(Equal(namespace))
		})

		It("PrivilegedUserCanReferenceImageStreamOfAnotherNamespace", func() {
			webServer := webServerFromImageStream(privilegedAppName, privateNamespace, privateImageStreamName)
			Expect(privilegedClient.Create(ctx, webServer)).Should(Succeed(),
				"a user who may read the ImageStream must still be able to use it")
			createdWebServers = append(createdWebServers, webServer)

			By("checking the operator deployed the image of the other namespace")
			Eventually(func() bool {
				return k8sClient.Get(ctx, types.NamespacedName{Name: privilegedAppName, Namespace: namespace}, &kbappsv1.Deployment{}) == nil
			}, "2m", "1s").Should(BeTrue(), "the operator never created the Deployment")
		})

		It("PrivilegedUserCanUpdateAWebServerWithoutChangingTheImageStream", func() {
			// An update that leaves the reference alone must not need the
			// permission re-checked, and must not be rejected. Retry only on
			// conflict, because the operator updates status concurrently.
			Eventually(func() error {
				webServer := &webserversv1alpha1.WebServer{}
				if err := privilegedClient.Get(ctx, types.NamespacedName{Name: privilegedAppName, Namespace: namespace}, webServer); err != nil {
					return err
				}
				webServer.Spec.Replicas = 2
				err := privilegedClient.Update(ctx, webServer)
				if err != nil && !apierrors.IsConflict(err) {
					StopTrying("an update that does not touch the ImageStream was refused").Wrap(err).Now()
				}
				return err
			}, "30s", "1s").Should(Succeed(),
				"an update that does not touch the ImageStream should be admitted")
		})

		// A reference moved to the WebServer's own namespace is reviewed like any
		// other - creating a WebServer in a namespace does not by itself carry
		// the permission to read the ImageStreams in it - and the user holds that
		// permission locally, so the move is admitted.
		It("PrivilegedUserCanMoveTheReferenceFromTheSharedNamespaceToItsOwn", func() {
			By("creating a WebServer pointing at a shared ImageStream of the openshift namespace")
			webServer := webServerFromImageStream(sharedToLocalAppName, sharedImageStreamNamespace, sharedImageStreamName)
			Expect(privilegedClient.Create(ctx, webServer)).Should(Succeed(),
				"the shared streams of the openshift namespace must be usable")
			createdWebServers = append(createdWebServers, webServer)

			By("moving the reference to an ImageStream of the WebServer's own namespace")
			// Retry on conflict: the operator writes to the WebServer while this
			// spec holds it.
			Eventually(func() error {
				stored := &webserversv1alpha1.WebServer{}
				if err := privilegedClient.Get(ctx, types.NamespacedName{Name: sharedToLocalAppName, Namespace: namespace}, stored); err != nil {
					return err
				}
				stored.Spec.WebImageStream.ImageStreamNamespace = namespace
				stored.Spec.WebImageStream.ImageStreamName = localImageStreamName
				return privilegedClient.Update(ctx, stored)
			}, "30s", "1s").Should(Succeed(),
				"a reference moved to the WebServer's own namespace must be admitted")

			By("checking the stored WebServer points at the local ImageStream")
			stored := &webserversv1alpha1.WebServer{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sharedToLocalAppName, Namespace: namespace}, stored)).
				Should(Succeed())
			Expect(stored.Spec.WebImageStream.ImageStreamNamespace).To(Equal(namespace))
			Expect(stored.Spec.WebImageStream.ImageStreamName).To(Equal(localImageStreamName))

			By("checking the operator deployed the application")
			Eventually(func() bool {
				return k8sClient.Get(ctx, types.NamespacedName{Name: sharedToLocalAppName, Namespace: namespace}, &kbappsv1.Deployment{}) == nil
			}, "2m", "1s").Should(BeTrue(), "the operator never created the Deployment")
		})

		// The positive counterpart of
		// TenantCannotMoveAnAdmittedWebServerToAnotherNamespace: the very move
		// the tenant is denied is admitted for a user entitled to the stream.
		// This is the only spec reaching an allowed SubjectAccessReview on the
		// update path; elsewhere the review only runs on creation.
		It("PrivilegedUserCanMoveTheReferenceToANamespaceItMayRead", func() {
			By("creating a WebServer pointing at an ImageStream of its own namespace")
			webServer := webServerFromImageStream(localToPrivateAppName, namespace, localImageStreamName)
			Expect(privilegedClient.Create(ctx, webServer)).Should(Succeed())
			createdWebServers = append(createdWebServers, webServer)

			By("moving the reference to the private namespace, which the privileged user may read")
			// Retry on conflict: the operator writes to the WebServer while this
			// spec holds it.
			Eventually(func() error {
				stored := &webserversv1alpha1.WebServer{}
				if err := privilegedClient.Get(ctx, types.NamespacedName{Name: localToPrivateAppName, Namespace: namespace}, stored); err != nil {
					return err
				}
				stored.Spec.WebImageStream.ImageStreamNamespace = privateNamespace
				stored.Spec.WebImageStream.ImageStreamName = privateImageStreamName
				return privilegedClient.Update(ctx, stored)
			}, "30s", "1s").Should(Succeed(),
				"a user who may read the ImageStream must be able to move the reference to it")

			By("checking the stored WebServer points at the private ImageStream")
			stored := &webserversv1alpha1.WebServer{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: localToPrivateAppName, Namespace: namespace}, stored)).
				Should(Succeed())
			Expect(stored.Spec.WebImageStream.ImageStreamNamespace).To(Equal(privateNamespace))
			Expect(stored.Spec.WebImageStream.ImageStreamName).To(Equal(privateImageStreamName))

			By("checking the operator deployed the application")
			Eventually(func() bool {
				return k8sClient.Get(ctx, types.NamespacedName{Name: localToPrivateAppName, Namespace: namespace}, &kbappsv1.Deployment{}) == nil
			}, "2m", "1s").Should(BeTrue(), "the operator never created the Deployment")
		})
	})
})
