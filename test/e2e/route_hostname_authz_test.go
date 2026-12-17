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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	routev1 "github.com/openshift/api/route/v1"
	webserversv1alpha1 "github.com/web-servers/jws-operator/api/v1alpha1"
	"github.com/web-servers/jws-operator/internal/controller"
	"github.com/web-servers/jws-operator/test/utils"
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

// The operator holds "create" on routes/custom-host, a privilege OpenShift
// withholds from the namespace-scoped edit and admin roles, and it creates the
// Route with that identity: spec.tlsConfig.routeHostname ends up in
// route.spec.host (templates.go generateRoute and generateSecureRoute). These
// tests check on a live cluster that a user who cannot claim a hostname
// directly cannot have the operator claim it for them, and that the hostnames
// a user is entitled to, and the generated one everybody may have, still work.
//
// Both identities are ServiceAccounts the test impersonates, so the suite's
// own kubeconfig needs permission to impersonate users (cluster-admin has it).
var _ = Describe("WebServerControllerTest", Ordered, func() {
	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(time.Second)

	Context("RouteHostnameAuthorizationTest", Ordered, func() {
		const (
			tenantSAName     = "route-authz-tenant"
			privilegedSAName = "route-authz-privileged"

			probeRouteName = "route-authz-probe"

			generatedAppName        = "route-authz-generated-app"
			noneAppName             = "route-authz-none-app"
			privilegedAppName       = "route-authz-privileged-app"
			privilegedUpdateAppName = "route-authz-privileged-update-app"
		)

		var (
			onOpenShift      bool
			tenantClient     client.Client
			privilegedClient client.Client

			// claimedHost is a hostname in the cluster's ingress domain that
			// nothing else serves, which is exactly what a squatter would pick.
			claimedHost string

			// updatedHost is a second such hostname, so that an update can
			// claim a name no other Route in these tests already holds.
			updatedHost string

			createdWebServers []*webserversv1alpha1.WebServer
		)

		// webServerWithHostname builds a minimal WebServer asking for the given
		// value of spec.tlsConfig.routeHostname.
		webServerWithHostname := func(name, routeHostname string) *webserversv1alpha1.WebServer {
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
					WebImage: &webserversv1alpha1.WebImageSpec{
						ApplicationImage: testImg,
					},
					TLSConfig: webserversv1alpha1.TLSConfig{
						RouteHostname: routeHostname,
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

		// grantRole creates a Role with the given rules and binds it to the
		// ServiceAccount.
		grantRole := func(serviceAccount string, rules []rbacv1.PolicyRule) {
			Expect(k8sClient.Create(ctx, &rbacv1.Role{
				ObjectMeta: metav1.ObjectMeta{Name: serviceAccount, Namespace: namespace},
				Rules:      rules,
			})).Should(Succeed(), "could not create the %s Role", serviceAccount)

			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: serviceAccount, Namespace: namespace},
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
			})).Should(Succeed(), "could not create the %s RoleBinding", serviceAccount)
		}

		// routeWithHost builds a Route claiming the given host directly, which
		// is the privilege the gate stands in front of.
		routeWithHost := func(name, host string) *routev1.Route {
			return &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Spec: routev1.RouteSpec{
					Host: host,
					To:   routev1.RouteTargetReference{Kind: "Service", Name: "nothing"},
				},
			}
		}

		// webServerRules mimics what namespace-scoped edit gets for this
		// operator: full control of WebServers and of Routes in the user's own
		// namespace, but no routes/custom-host, which OpenShift keeps out of
		// edit and admin.
		webServerRules := []rbacv1.PolicyRule{
			{
				APIGroups: []string{"web.servers.org"},
				Resources: []string{"webservers"},
				Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
			},
			{
				APIGroups: []string{"route.openshift.io"},
				Resources: []string{"routes"},
				Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
			},
		}

		BeforeAll(func() {
			onOpenShift = controller.IsOpenShift(cfg)
			if !onOpenShift {
				Skip("Route hostname authorization tests only run on OpenShift")
			}

			By("learning the cluster's ingress domain from a Route the router names itself")
			probe := &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{Name: probeRouteName, Namespace: namespace},
				Spec: routev1.RouteSpec{
					To: routev1.RouteTargetReference{Kind: "Service", Name: "nothing"},
				},
			}
			Expect(k8sClient.Create(ctx, probe)).Should(Succeed(), "could not create the probe Route")

			var generatedHost string
			Eventually(func() string {
				found := &routev1.Route{}
				if k8sClient.Get(ctx, types.NamespacedName{Name: probeRouteName, Namespace: namespace}, found) != nil {
					return ""
				}
				generatedHost = utils.GetHost(found)
				return generatedHost
			}, "2m", "1s").ShouldNot(BeEmpty(), "the router never assigned the probe Route a host")

			// The generated host is "<route>-<namespace>.<ingress domain>";
			// keep the domain and claim a name under it that nothing serves.
			_, domain, ok := strings.Cut(generatedHost, ".")
			Expect(ok).To(BeTrue(), "expected router-assigned host %q to contain a domain", generatedHost)
			claimedHost = "route-authz-claimed-" + namespace + "." + domain
			updatedHost = "route-authz-updated-" + namespace + "." + domain

			Expect(k8sClient.Delete(ctx, probe)).Should(Succeed())

			By("creating an unprivileged tenant that may not claim a hostname")
			Expect(k8sClient.Create(ctx, &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: tenantSAName, Namespace: namespace},
			})).Should(Succeed())
			grantRole(tenantSAName, webServerRules)
			tenantClient = impersonatingClient(tenantSAName)

			By("creating a privileged user that holds routes/custom-host")
			Expect(k8sClient.Create(ctx, &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: privilegedSAName, Namespace: namespace},
			})).Should(Succeed())
			grantRole(privilegedSAName, append(webServerRules, rbacv1.PolicyRule{
				APIGroups: []string{"route.openshift.io"},
				Resources: []string{"routes/custom-host"},
				Verbs:     []string{"create", "update"},
			}))
			privilegedClient = impersonatingClient(privilegedSAName)
		})

		AfterAll(func() {
			if !onOpenShift {
				return
			}

			for _, webServer := range createdWebServers {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, webServer))).Should(Succeed())
			}

			for _, name := range []string{tenantSAName, privilegedSAName} {
				meta := metav1.ObjectMeta{Name: name, Namespace: namespace}
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &rbacv1.RoleBinding{ObjectMeta: meta}))).Should(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &rbacv1.Role{ObjectMeta: meta}))).Should(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.ServiceAccount{ObjectMeta: meta}))).Should(Succeed())
			}

			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{Name: probeRouteName, Namespace: namespace},
			}))).Should(Succeed())
		})

		// These two specs are the control: they establish that the tenant
		// really cannot claim a hostname while the privileged user can, so that
		// a denial below can only come from the routeHostname gate.
		It("ControlTenantCannotClaimAHostnameDirectly", func() {
			err := tenantClient.Create(ctx, routeWithHost("route-authz-control-tenant", claimedHost))
			Expect(err).To(HaveOccurred(), "the tenant must not be able to create a Route with a custom host")
			Expect(apierrors.IsForbidden(err) || apierrors.IsInvalid(err)).To(BeTrue(),
				"expected the custom-host check to refuse the Route, got: %v", err)
		})

		It("ControlPrivilegedUserCanClaimAHostnameDirectly", func() {
			route := routeWithHost("route-authz-control-privileged", claimedHost)
			Expect(privilegedClient.Create(ctx, route)).Should(Succeed(),
				"the privileged user should be able to claim a host, otherwise the control above proves nothing")
			Expect(client.IgnoreNotFound(privilegedClient.Delete(ctx, route))).Should(Succeed())
		})

		It("TenantCannotClaimARouteHostname", func() {
			webServer := webServerWithHostname("route-authz-squat", claimedHost)

			err := tenantClient.Create(ctx, webServer)
			Expect(err).To(HaveOccurred(), "the tenant must not be able to claim a hostname through the operator")
			Expect(err.Error()).To(ContainSubstring("routes/custom-host"))
			Expect(err.Error()).To(ContainSubstring(claimedHost))

			By("checking that the operator deployed nothing for the rejected WebServer")
			Consistently(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "route-authz-squat", Namespace: namespace}, &kbappsv1.Deployment{})
				return apierrors.IsNotFound(err)
			}, "15s", "3s").Should(BeTrue(), "a Deployment appeared for a WebServer that was rejected")
		})

		It("TenantCannotClaimATlsRouteHostname", func() {
			// generateSecureRoute copies the value after the "tls:" prefix into
			// spec.host, so the passthrough path needs the same permission.
			webServer := webServerWithHostname("route-authz-tls-squat", "tls:"+claimedHost)

			err := tenantClient.Create(ctx, webServer)
			Expect(err).To(HaveOccurred(), "the passthrough Route must be gated too")
			Expect(err.Error()).To(ContainSubstring("routes/custom-host"))
			Expect(err.Error()).To(ContainSubstring(claimedHost))
		})

		It("TenantCanCreateAWebServerWithoutARouteHostname", func() {
			webServer := webServerWithHostname(generatedAppName, "")
			Expect(tenantClient.Create(ctx, webServer)).Should(Succeed(),
				"the generated hostname must stay available to ordinary tenants")
			createdWebServers = append(createdWebServers, webServer)

			By("checking the operator deployed the application")
			Eventually(func() bool {
				return k8sClient.Get(ctx, types.NamespacedName{Name: generatedAppName, Namespace: namespace}, &kbappsv1.Deployment{}) == nil
			}, "2m", "1s").Should(BeTrue(), "the operator never created the Deployment")

			By("checking the Route carries a generated host, not one the tenant chose")
			Eventually(func() string {
				route := &routev1.Route{}
				if k8sClient.Get(ctx, types.NamespacedName{Name: generatedAppName, Namespace: namespace}, route) != nil {
					return ""
				}
				return utils.GetHost(route)
			}, "2m", "1s").ShouldNot(BeEmpty(), "the Route never got a host")
		})

		It("TenantCanAskForNoRouteAtAll", func() {
			webServer := webServerWithHostname(noneAppName, "NONE")
			Expect(tenantClient.Create(ctx, webServer)).Should(Succeed(),
				"NONE claims no hostname, so it needs no permission")
			createdWebServers = append(createdWebServers, webServer)

			By("checking the operator deployed the application")
			Eventually(func() bool {
				return k8sClient.Get(ctx, types.NamespacedName{Name: noneAppName, Namespace: namespace}, &kbappsv1.Deployment{}) == nil
			}, "2m", "1s").Should(BeTrue(), "the operator never created the Deployment")
		})

		It("TenantCannotClaimARouteHostnameByUpdate", func() {
			By("fetching the admitted WebServer as the tenant")
			webServer := &webserversv1alpha1.WebServer{}
			Expect(tenantClient.Get(ctx, types.NamespacedName{Name: generatedAppName, Namespace: namespace}, webServer)).
				Should(Succeed())

			webServer.Spec.TLSConfig.RouteHostname = claimedHost
			err := tenantClient.Update(ctx, webServer)
			Expect(err).To(HaveOccurred(), "the tenant must not be able to claim a hostname by update")
			Expect(err.Error()).To(ContainSubstring("routes/custom-host"))

			By("checking the stored WebServer still claims no hostname")
			Consistently(func() string {
				stored := &webserversv1alpha1.WebServer{}
				if k8sClient.Get(ctx, types.NamespacedName{Name: generatedAppName, Namespace: namespace}, stored) != nil {
					return "<unreadable>"
				}
				return stored.Spec.TLSConfig.RouteHostname
			}, "15s", "3s").Should(BeEmpty())
		})

		It("PrivilegedUserCanClaimARouteHostname", func() {
			webServer := webServerWithHostname(privilegedAppName, claimedHost)
			Expect(privilegedClient.Create(ctx, webServer)).Should(Succeed(),
				"a user who may claim the hostname must still be able to use it")
			createdWebServers = append(createdWebServers, webServer)

			By("checking the operator created the Route with the claimed host")
			Eventually(func() string {
				route := &routev1.Route{}
				if k8sClient.Get(ctx, types.NamespacedName{Name: privilegedAppName, Namespace: namespace}, route) != nil {
					return ""
				}
				return route.Spec.Host
			}, "2m", "1s").Should(Equal(claimedHost), "the operator never created the Route with the claimed host")
		})

		It("PrivilegedUserCanUpdateAWebServerWithoutChangingTheHostname", func() {
			// An update that leaves the hostname alone must not need the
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
					StopTrying("an update that does not touch the hostname was refused").Wrap(err).Now()
				}
				return err
			}, "30s", "1s").Should(Succeed(),
				"an update that does not touch the hostname should be admitted")
		})

		// The mirror image of TenantCannotClaimARouteHostnameByUpdate: the
		// same edit, made by a user who holds routes/custom-host, has to be
		// admitted and has to reach the Route.
		//
		// The WebServer starts at "NONE" so that no Route exists yet when the
		// hostname is claimed: the controller's createRoute only creates a
		// Route it cannot find and never rewrites the host of one already
		// there (helper.go createRoute), so this is the path on which an
		// updated hostname actually reaches route.spec.host.
		It("PrivilegedUserCanClaimARouteHostnameByUpdate", func() {
			By("creating a WebServer that claims no hostname at all")
			webServer := webServerWithHostname(privilegedUpdateAppName, "NONE")
			Expect(privilegedClient.Create(ctx, webServer)).Should(Succeed())
			createdWebServers = append(createdWebServers, webServer)

			By("checking the operator deployed the application")
			Eventually(func() bool {
				return k8sClient.Get(ctx, types.NamespacedName{Name: privilegedUpdateAppName, Namespace: namespace}, &kbappsv1.Deployment{}) == nil
			}, "2m", "1s").Should(BeTrue(), "the operator never created the Deployment")

			By("claiming a hostname by update as the privileged user")
			// Retried only on conflict: the operator writes the WebServer's
			// status while this runs, and a stale resourceVersion says
			// nothing about whether the claim was authorized.
			Eventually(func() error {
				stored := &webserversv1alpha1.WebServer{}
				if err := privilegedClient.Get(ctx, types.NamespacedName{Name: privilegedUpdateAppName, Namespace: namespace}, stored); err != nil {
					return err
				}

				stored.Spec.TLSConfig.RouteHostname = updatedHost
				err := privilegedClient.Update(ctx, stored)
				if err != nil && !apierrors.IsConflict(err) {
					StopTrying("the privileged user's claim was refused").Wrap(err).Now()
				}
				return err
			}, "2m", "1s").Should(Succeed(),
				"a user holding routes/custom-host must be able to claim a hostname by update")

			By("checking the stored WebServer carries the claimed hostname")
			stored := &webserversv1alpha1.WebServer{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: privilegedUpdateAppName, Namespace: namespace}, stored)).Should(Succeed())
			Expect(stored.Spec.TLSConfig.RouteHostname).To(Equal(updatedHost))

			By("checking the operator created the Route with the claimed host")
			Eventually(func() string {
				route := &routev1.Route{}
				if k8sClient.Get(ctx, types.NamespacedName{Name: privilegedUpdateAppName, Namespace: namespace}, route) != nil {
					return ""
				}
				return route.Spec.Host
			}, "2m", "1s").Should(Equal(updatedHost), "the operator never created the Route with the claimed host")
		})
	})
})
