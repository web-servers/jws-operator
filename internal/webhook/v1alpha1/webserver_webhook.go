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
	"fmt"
	"strings"
	"sync"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	webserversv1alpha1 "github.com/web-servers/jws-operator/api/v1alpha1"
	"github.com/web-servers/jws-operator/internal/controller"
)

// nolint:unused
// log is for logging in this package.
var webserverlog = logf.Log.WithName("webserver-resource")

// SetupWebServerWebhookWithManager registers the webhook for WebServer in the manager.
func SetupWebServerWebhookWithManager(mgr ctrl.Manager) error {
	isOpenShift := controller.IsOpenShift(mgr.GetConfig())
	webserverlog.Info("Setting up the WebServer validating webhook", "isOpenShift", isOpenShift)
	return ctrl.NewWebhookManagedBy(mgr, &webserversv1alpha1.WebServer{}).
		WithValidator(&WebServerCustomValidator{
			Client:      mgr.GetClient(),
			IsOpenShift: isOpenShift,
		}).
		Complete()
}

// TODO(user): EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!

// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
// NOTE: The 'path' attribute must follow a specific pattern and should not be modified directly here.
// Modifying the path for an invalid path can cause API server errors; failing to locate the webhook.
// +kubebuilder:webhook:path=/validate-web-servers-org-v1alpha1-webserver,mutating=false,failurePolicy=fail,sideEffects=None,groups=web.servers.org,resources=webservers,verbs=create;update;delete,versions=v1alpha1,name=vwebserver-v1alpha1.kb.io,admissionReviewVersions=v1

// WebServerCustomValidator struct is responsible for validating the WebServer resource
// when it is created, updated, or deleted.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type WebServerCustomValidator struct {
	// Client is used to submit SubjectAccessReviews when authorizing privileged
	// fields such as spec.webImageStream.imageStreamNamespace. It may be nil, in
	// which case the authorization check fails closed.
	Client client.Client
	// IsOpenShift tells whether the cluster is OpenShift. The ImageStream
	// authorization check only applies there, since ImageStreams only exist on
	// OpenShift and the controller refuses spec.webImageStream elsewhere.
	IsOpenShift bool
}

type AppRegistry struct {
	mu      sync.RWMutex
	allApps map[string][]WebApp
}

type WebApp struct {
	WebServerName string
	AppName       string
}

var _ admission.Validator[*webserversv1alpha1.WebServer] = &WebServerCustomValidator{}
var registry = AppRegistry{
	allApps: make(map[string][]WebApp),
}

// ValidateCreate implements admission.Validator so a webhook will be registered for the type WebServer.
func (v *WebServerCustomValidator) ValidateCreate(ctx context.Context, webserver *webserversv1alpha1.WebServer) (admission.Warnings, error) {
	webserverlog.Info("Validation for WebServer upon creation",
		"name", webserver.Name, "namespace", webserver.Namespace,
		"applicationName", webserver.Spec.ApplicationName)

	// The local check runs first: there is no point paying for a
	// SubjectAccessReview round trip on a WebServer that is refused anyway.
	if err := checkSecurityContext(webserver); err != nil {
		return nil, err
	}

	if err := v.checkImageStreamNamespace(ctx, nil, webserver); err != nil {
		return nil, err
	}

	if err := v.checkRouteHostname(ctx, nil, webserver); err != nil {
		return nil, err
	}

	return checkApplicationName(webserver)
}

// ValidateUpdate implements admission.Validator so a webhook will be registered for the type WebServer.
func (v *WebServerCustomValidator) ValidateUpdate(ctx context.Context, oldWebserver, webserver *webserversv1alpha1.WebServer) (admission.Warnings, error) {
	webserverlog.Info("Validation for WebServer upon update",
		"name", webserver.Name, "namespace", webserver.Namespace,
		"applicationName", webserver.Spec.ApplicationName)

	if err := checkSecurityContext(webserver); err != nil {
		return nil, err
	}

	if err := v.checkImageStreamNamespace(ctx, oldWebserver, webserver); err != nil {
		return nil, err
	}

	if err := v.checkRouteHostname(ctx, oldWebserver, webserver); err != nil {
		return nil, err
	}

	return checkApplicationName(webserver)
}

// ValidateDelete implements admission.Validator so a webhook will be registered for the type WebServer.
func (v *WebServerCustomValidator) ValidateDelete(_ context.Context, webserver *webserversv1alpha1.WebServer) (admission.Warnings, error) {
	webserverlog.Info("Validation for WebServer upon deletion", "name", webserver.GetName())

	list := registry.allApps[webserver.Namespace]
	for i, web := range list {
		if web.WebServerName == webserver.Name {
			// Remove the item by slicing around it
			registry.allApps[webserver.Namespace] = append(list[:i], list[i+1:]...)
			break
		}
	}

	return nil, nil
}

// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

// checkImageStreamNamespace makes sure that the user submitting the WebServer
// is allowed to read the ImageStream the operator would resolve on their
// behalf.
//
// The operator holds "get" on imagestreams cluster wide, a reach that the
// namespace-scoped edit and admin roles do not have, and
// spec.webImageStream.imageStreamNamespace names the namespace it reads from.
// The controller resolves that ImageStream (helper.go
// webImageSourceConfiguration), deploys its status.dockerImageRepository as the
// application image, and points the s2i build "from" at it (templates.go
// generateBuildConfig), so without this check any user able to create a
// WebServer could have the operator read, disclose and run an image from a
// namespace they cannot read themselves.
//
// Every reference is reviewed, the WebServer's own namespace included: being
// allowed to create a WebServer in a namespace does not by itself carry the
// permission to read the ImageStreams in it. Shared streams, such as the ones
// in the "openshift" namespace, stay usable because every authenticated user
// is allowed to read those.
//
// An empty namespace is reviewed as the WebServer's own. It names no namespace
// the operator can resolve - the controller's ImageStream lookup (helper.go
// webImageSourceConfiguration) asks for one with no namespace, gets nothing
// back and gives up - so such a WebServer deploys nothing either way. Reviewing
// the empty string as written would ask the authorizer about every namespace at
// once, which no namespace-scoped role answers to, and the WebServer would be
// refused for a permission its author never asked for.
//
// oldWebserver is nil on creation. On update the check only runs when the
// ImageStream reference changes, so that an already authorized reference does
// not have to be re-authorized on every unrelated edit.
func (v *WebServerCustomValidator) checkImageStreamNamespace(ctx context.Context, oldWebserver, webserver *webserversv1alpha1.WebServer) error {
	// ImageStreams, and hence cross-namespace references to them, only exist on
	// OpenShift. The controller rejects spec.webImageStream elsewhere.
	if !v.IsOpenShift {
		return nil
	}

	imageStream := webserver.Spec.WebImageStream
	if imageStream == nil {
		return nil
	}

	imageStreamNamespace := imageStream.ImageStreamNamespace
	imageStreamName := imageStream.ImageStreamName

	// The reference is unchanged, so it was authorized when it was first set.
	if oldWebserver != nil && oldWebserver.Spec.WebImageStream != nil &&
		oldWebserver.Spec.WebImageStream.ImageStreamNamespace == imageStreamNamespace &&
		oldWebserver.Spec.WebImageStream.ImageStreamName == imageStreamName {
		return nil
	}

	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return fmt.Errorf("spec.webImageStream.imageStreamNamespace: cannot authorize the request: %w", err)
	}

	// The object the API server hands to admission carries its namespace; fall
	// back to the request's should it ever not.
	ownNamespace := webserver.Namespace
	if ownNamespace == "" {
		ownNamespace = req.Namespace
	}

	// Review an empty namespace as the WebServer's own. Left empty it would
	// instead mean "in any namespace", which a namespace-scoped role never
	// grants, so a WebServer naming no namespace would be refused as an
	// authorization failure rather than left to the controller.
	if imageStreamNamespace == "" {
		imageStreamNamespace = ownNamespace
	}

	if v.Client == nil {
		return errors.New("spec.webImageStream.imageStreamNamespace: cannot authorize the request: no API client configured")
	}

	extra := make(map[string]authorizationv1.ExtraValue, len(req.UserInfo.Extra))
	for key, value := range req.UserInfo.Extra {
		extra[key] = authorizationv1.ExtraValue(value)
	}

	review := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   req.UserInfo.Username,
			UID:    req.UserInfo.UID,
			Groups: req.UserInfo.Groups,
			Extra:  extra,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: imageStreamNamespace,
				Verb:      "get",
				Group:     "image.openshift.io",
				Resource:  "imagestreams",
				Name:      imageStreamName,
			},
		},
	}

	if err := v.Client.Create(ctx, review); err != nil {
		return fmt.Errorf("spec.webImageStream.imageStreamNamespace: cannot authorize the request: %w", err)
	}

	if !review.Status.Allowed || review.Status.Denied {
		webserverlog.Info("Denied a WebServer referencing an ImageStream in another namespace",
			"user", req.UserInfo.Username, "namespace", ownNamespace,
			"imageStreamNamespace", imageStreamNamespace, "imageStreamName", imageStreamName,
			"reason", review.Status.Reason)
		return fmt.Errorf(
			"spec.webImageStream.imageStreamNamespace: user %q is not allowed to use the image stream %q of the %q namespace: it requires the \"get\" permission on \"imagestreams\" there; reference an image stream of the %q namespace instead",
			req.UserInfo.Username, imageStreamName, imageStreamNamespace, ownNamespace)
	}

	return nil
}

// customRouteHost returns the host the controller would stamp into
// route.spec.host for the given spec.tlsConfig.routeHostname, or "" when the
// value asks for no Route or for the generated hostname.
//
// It mirrors the controller: "NONE" and the empty value produce no custom
// host (templates.go generateRoute falls back to spec.subdomain), a value
// prefixed with "tls" selects the passthrough Route and carries the host
// after the "tls:" prefix (generateSecureRoute), and anything else is used
// verbatim.
func customRouteHost(routeHostname string) string {
	if routeHostname == "" || routeHostname == "NONE" {
		return ""
	}

	if strings.HasPrefix(routeHostname, "tls") {
		// A bare "tls", and a prefix with nothing after it, leave the host
		// unset and let the router generate one.
		if len(routeHostname) <= 4 {
			return ""
		}
		return routeHostname[4:]
	}

	return routeHostname
}

// checkRouteHostname authorizes spec.tlsConfig.routeHostname against the
// requester.
//
// The operator's service account holds "create" on routes/custom-host, a
// privilege OpenShift deliberately withholds from the namespace-scoped edit
// and admin roles, and the controller copies the field straight into
// route.spec.host (templates.go generateRoute and generateSecureRoute) before
// creating the Route with its own identity. Without this check any user able
// to create a WebServer could claim a hostname they are not entitled to:
// taking traffic meant for that name at the cluster ingress, and blocking the
// team that is entitled to it from ever claiming it.
//
// Leaving the field empty needs no review, because the Route then carries the
// operator-generated spec.subdomain instead of a host of the user's choosing.
//
// oldWebserver is nil on creation. On update the check only runs when the
// hostname changes, so that an already authorized value does not have to be
// re-authorized on every unrelated edit.
func (v *WebServerCustomValidator) checkRouteHostname(ctx context.Context, oldWebserver, webserver *webserversv1alpha1.WebServer) error {
	// Routes, and hence custom hosts, only exist on OpenShift. The controller
	// creates no Route elsewhere.
	if !v.IsOpenShift {
		return nil
	}

	routeHostname := webserver.Spec.TLSConfig.RouteHostname

	// Nothing is claimed, so there is nothing to authorize.
	host := customRouteHost(routeHostname)
	if host == "" {
		return nil
	}

	// The hostname is unchanged, so it was authorized when it was first set.
	if oldWebserver != nil && oldWebserver.Spec.TLSConfig.RouteHostname == routeHostname {
		return nil
	}

	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return fmt.Errorf("spec.tlsConfig.routeHostname: cannot authorize the request: %w", err)
	}

	if v.Client == nil {
		return errors.New("spec.tlsConfig.routeHostname: cannot authorize the request: no API client configured")
	}

	// The object the API server hands to admission carries its namespace; fall
	// back to the request's should it ever not.
	ownNamespace := webserver.Namespace
	if ownNamespace == "" {
		ownNamespace = req.Namespace
	}

	extra := make(map[string]authorizationv1.ExtraValue, len(req.UserInfo.Extra))
	for key, value := range req.UserInfo.Extra {
		extra[key] = authorizationv1.ExtraValue(value)
	}

	review := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   req.UserInfo.Username,
			UID:    req.UserInfo.UID,
			Groups: req.UserInfo.Groups,
			Extra:  extra,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace:   ownNamespace,
				Verb:        "create",
				Group:       "route.openshift.io",
				Resource:    "routes",
				Subresource: "custom-host",
			},
		},
	}

	if err := v.Client.Create(ctx, review); err != nil {
		return fmt.Errorf("spec.tlsConfig.routeHostname: cannot authorize the request: %w", err)
	}

	if !review.Status.Allowed || review.Status.Denied {
		webserverlog.Info("Denied a WebServer claiming a custom route hostname",
			"user", req.UserInfo.Username, "namespace", ownNamespace,
			"routeHostname", routeHostname, "host", host, "reason", review.Status.Reason)
		return fmt.Errorf(
			"spec.tlsConfig.routeHostname: user %q is not allowed to claim the route hostname %q: it requires the \"create\" permission on \"routes/custom-host\" in the %q namespace; leave the field empty to be given a generated hostname instead",
			req.UserInfo.Username, host, ownNamespace)
	}

	return nil
}

// checkSecurityContext refuses the spec.securityContext settings that the
// operator will not put on an application container.
//
// The operator creates the application pods itself, so every value of that
// field is something the operator asks for on behalf of whoever wrote the
// WebServer. A privileged or capability-carrying container is never needed to
// run a web server, and granting one through the operator hides who asked for
// it from any admission policy that treats operator-created pods differently
// from tenant-created ones.
//
// The controller drops these settings as well (templates.go
// generateSecurityContext), so a WebServer that was stored before this check
// existed still gets a hardened container. Refusing them here is what makes
// that visible instead of silent.
func checkSecurityContext(webserver *webserversv1alpha1.WebServer) error {
	securityContext := webserver.Spec.SecurityContext
	if securityContext == nil {
		return nil
	}

	var rejected []string

	if securityContext.Privileged != nil && *securityContext.Privileged {
		rejected = append(rejected, "privileged must not be true")
	}

	if securityContext.AllowPrivilegeEscalation != nil && *securityContext.AllowPrivilegeEscalation {
		rejected = append(rejected, "allowPrivilegeEscalation must not be true")
	}

	if securityContext.Capabilities != nil && len(securityContext.Capabilities.Add) > 0 {
		rejected = append(rejected, fmt.Sprintf("capabilities.add must be empty, got %v", securityContext.Capabilities.Add))
	}

	if securityContext.RunAsNonRoot != nil && !*securityContext.RunAsNonRoot {
		rejected = append(rejected, "runAsNonRoot must not be false")
	}

	if securityContext.RunAsUser != nil && *securityContext.RunAsUser == 0 {
		rejected = append(rejected, "runAsUser must not be 0")
	}

	if securityContext.ProcMount != nil && *securityContext.ProcMount != corev1.DefaultProcMount {
		rejected = append(rejected, fmt.Sprintf("procMount must be %q, got %q", corev1.DefaultProcMount, *securityContext.ProcMount))
	}

	if securityContext.SeccompProfile != nil &&
		securityContext.SeccompProfile.Type == corev1.SeccompProfileTypeUnconfined {
		rejected = append(rejected, "seccompProfile.type must not be Unconfined")
	}

	if securityContext.SELinuxOptions != nil {
		rejected = append(rejected, "seLinuxOptions must not be set")
	}

	if securityContext.AppArmorProfile != nil &&
		securityContext.AppArmorProfile.Type == corev1.AppArmorProfileTypeUnconfined {
		rejected = append(rejected, "appArmorProfile.type must not be Unconfined")
	}

	if len(rejected) == 0 {
		return nil
	}

	webserverlog.Info("Denied a WebServer asking for a privileged application container",
		"name", webserver.Name, "namespace", webserver.Namespace, "rejected", rejected)

	return fmt.Errorf("spec.securityContext: the operator will not run the application container with these settings: %s",
		strings.Join(rejected, ", "))
}

func checkApplicationName(webserver *webserversv1alpha1.WebServer) (admission.Warnings, error) {
	// Acquire a Write Lock immediately
	registry.mu.Lock()
	// Ensure the lock is released when the function exits
	defer registry.mu.Unlock()

	appName := webserver.Spec.ApplicationName
	webserverName := webserver.Name
	namespace := webserver.Namespace

	list := registry.allApps[namespace]

	for i := range list {
		// Webserver is managing existing app - OK
		if list[i].WebServerName == webserverName && list[i].AppName == appName {
			return nil, nil
		}

		// Webserver updated app name - need to search whether app name is available in that namespace
		if list[i].WebServerName == webserverName && list[i].AppName != appName {
			for j := range list {
				if list[j].AppName == appName {
					// Application name already used - return error
					return nil, errors.New("application name is already used")
				}
			}
			// Application name can be used
			list[i].AppName = appName
			return nil, nil
		}

		// Application name is used by other webserver
		if list[i].WebServerName != webserverName && list[i].AppName == appName {
			return nil, errors.New("application name is already used")
		}
	}

	// Application name can be used
	registry.allApps[namespace] = append(registry.allApps[namespace], WebApp{WebServerName: webserverName, AppName: appName})

	return nil, nil
}
