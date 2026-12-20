package e2e_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/transport/spdy"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	discoveryv1 "github.com/garoze/muninn/gen/discovery/v1"
	"github.com/garoze/muninn/internal/kube"
	"github.com/garoze/muninn/test/chartutil"
)

const (
	deployNamespace = "muninn-system"
	localPort       = 15010 // distinct from `make run`'s default port
	podPort         = 5010
	e2eNamespace    = "chiba"
	helmRelease     = "muninn"

	// A non-"latest" tag defaults to imagePullPolicy: IfNotPresent, so the
	// deployed Pod uses this locally-loaded build rather than re-pulling
	// the real published image under the same tag the chart's default
	// values would otherwise reference.
	// The fallback, for a cluster that cannot pull from a registry on this
	// host and needs `make image load` instead.
	localImageRepo = "ghcr.io/garoze/muninn"
	localImageTag  = "local"
	localImage     = localImageRepo + ":" + localImageTag
)

var deployAppLabels = client.MatchingLabels{"app": "muninn"}
var webhookAppLabels = client.MatchingLabels{"app": "muninn-webhook"}

const injectPodName = "netrunner"

// TestE2E installs the in-tree chart against a real cluster and exercises
// the result through the real gRPC wire protocol over a port-forward.
//
// The image comes from MUNINN_E2E_IMAGE, which `make test-e2e` sets after
// building into a local registry the cluster pulls from. That path needs no
// root, unlike importing into k3s's containerd, whose socket is root-owned.
// Without the variable it falls back to the tag `make image load` produces,
// for a cluster that cannot reach such a registry.
func TestE2E(t *testing.T) {
	if os.Getenv("MUNINN_IT_E2E") != "1" {
		t.Skip("set MUNINN_IT_E2E=1 to run e2e tests against a real cluster")
	}

	repoRoot := repoRoot(t)
	cfg, err := loadKubeConfig()
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}

	scheme, err := kube.NewScheme()
	if err != nil {
		t.Fatalf("new scheme: %v", err)
	}

	k8sClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	// Self-contained fixtures in a distinct namespace, so this doesn't
	// collide with sample data a human may have already applied by hand.
	// Namespace deletion is asynchronous, so back-to-back runs would
	// otherwise fail here against the previous run's teardown.
	waitForNamespaceGone(t, k8sClient, e2eNamespace, 60*time.Second)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: e2eNamespace}}
	if err := k8sClient.Create(context.Background(), ns); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(context.Background(), ns)
	})

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "runtime-config",
			Namespace: e2eNamespace,
			Labels:    map[string]string{"muninn.io/config": "runtime"},
		},
		Data: map[string]string{
			"LOG_LEVEL":    "info",
			"DISPLAY_NAME": "E2E Test Namespace",
		},
	}
	if err := k8sClient.Create(context.Background(), cm); err != nil {
		t.Fatalf("create configmap: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(context.Background(), cm)
	})

	chartutil.EnsureDependencies(t)

	// Teardown deletes the namespace, and Helm cannot write its release record
	// into one that is still terminating - so a run started straight after a
	// previous teardown fails at install without this.
	waitForNamespaceGone(t, k8sClient, deployNamespace, 60*time.Second)

	// Resolver only for now; the webhook subtest below turns it on with an
	// upgrade, which is also the sequence a cluster without cert-manager
	// already serving has to follow.
	helmDeploy(t, repoRoot, nil, "install", "webhook.enabled=false")
	t.Cleanup(func() {
		helmUninstall(t, repoRoot, nil)
		// Helm never deletes a namespace --create-namespace made, and
		// cert-manager leaves the issued Secret in it.
		deployNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: deployNamespace}}
		if err := k8sClient.Delete(context.Background(), deployNS); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete namespace %s: %v", deployNamespace, err)
		}
	})

	podName := waitForPodReady(t, k8sClient, deployNamespace, 90*time.Second, deployAppLabels)
	if podName == "" {
		checkNotImagePullError(t, k8sClient, deployNamespace)
		t.Fatal("pod never reached Ready within timeout")
	}

	stopCh, readyCh := make(chan struct{}), make(chan struct{})
	pfErrCh := startPortForward(t, cfg, deployNamespace, podName, localPort, podPort, stopCh, readyCh)
	t.Cleanup(func() { close(stopCh) })

	select {
	case <-readyCh:
	case err := <-pfErrCh:
		t.Fatalf("port-forward failed: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("port-forward never became ready")
	}

	conn, err := grpc.NewClient(
		fmt.Sprintf("localhost:%d", localPort),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	discoveryClient := discoveryv1.NewDiscoveryServiceClient(conn)

	eventually(t, 20*time.Second, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		resp, err := discoveryClient.Query(ctx, &discoveryv1.QueryRequest{
			Namespace: e2eNamespace,
			Keys:      []string{"LOG_LEVEL", "DISPLAY_NAME"},
		})
		if err != nil {
			return false
		}

		values := map[string]any{}
		for _, kv := range resp.GetValues() {
			values[kv.GetKey()] = kv.GetValue().AsInterface()
		}

		return values["LOG_LEVEL"] == "info" && values["DISPLAY_NAME"] == "E2E Test Namespace"
	}, "deployed Muninn did not return expected data for the e2e test namespace")

	t.Run("Describe lists the active config sources", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		resp, err := discoveryClient.Describe(ctx, &discoveryv1.DescribeRequest{})
		if err != nil {
			t.Fatalf("describe: %v", err)
		}
		if len(resp.GetSources()) == 0 {
			t.Fatal("expected at least one config source")
		}
	})

	t.Run("mutating webhook injects a working config file with drift reload", func(t *testing.T) {
		if !certManagerInstalled(k8sClient) {
			t.Skip("cert-manager not installed - required by the chart's default certificate mode, see README Prerequisites")
		}

		clientset, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			t.Fatalf("new clientset: %v", err)
		}

		helmDeploy(t, repoRoot, nil, "upgrade")
		// Back off to resolver-only rather than leaning on the uninstall
		// below, so removing the webhook independently stays covered.
		t.Cleanup(func() { helmDeploy(t, repoRoot, nil, "upgrade", "webhook.enabled=false") })

		// Bound the blast radius before anything can trigger the webhook -
		// failurePolicy: Fail would otherwise block Pod admission cluster-wide.
		scopeWebhookToNamespace(t, k8sClient, e2eNamespace)

		if podName := waitForPodReady(t, k8sClient, deployNamespace, 60*time.Second, webhookAppLabels); podName == "" {
			t.Fatal("muninn-webhook pod never reached Ready - check cert-manager issued muninn-webhook-tls in time")
		}

		injectPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      injectPodName,
				Namespace: e2eNamespace,
				Labels:    map[string]string{"app": injectPodName, "muninn.io/inject": "true"},
			},
			Spec: corev1.PodSpec{
				// Deliberately not root. The injected containers run as the
				// image's own non-root user and write the config file, so a
				// consumer running as root can read it whatever its mode is -
				// which is how a file readable only by its owner went
				// unnoticed. A different non-root user is the ordinary case
				// and the one that actually exercises the permissions.
				SecurityContext: &corev1.PodSecurityContext{
					RunAsUser:    ptr.To[int64](12000),
					RunAsGroup:   ptr.To[int64](12000),
					RunAsNonRoot: ptr.To(true),
				},
				Containers: []corev1.Container{
					{
						Name:    "app",
						Image:   "busybox:1.36",
						Command: []string{"sleep", "3600"},
					},
				},
			},
		}
		if err := k8sClient.Create(context.Background(), injectPod); err != nil {
			t.Fatalf("create labeled pod: %v", err)
		}
		t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), injectPod) })

		// 120s: busybox is pulled from a real registry, unlike this suite's
		// other pre-loaded images.
		if podName := waitForPodReady(t, k8sClient, e2eNamespace, 120*time.Second, client.MatchingLabels{"app": injectPodName}); podName == "" {
			t.Fatal("labeled pod never reached Ready - webhook injection may not have run, or busybox:1.36 pull timed out")
		}

		// The same key as an annotation is not an opt-in: the registration
		// selects on the label, so this Pod never reaches the webhook. Create
		// returns the admitted object, so no need to wait for it to run.
		annotatedOnly := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        injectPodName + "-annotated",
				Namespace:   e2eNamespace,
				Annotations: map[string]string{"muninn.io/inject": "true"},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: "busybox:1.36", Command: []string{"sleep", "3600"}}},
			},
		}
		if err := k8sClient.Create(context.Background(), annotatedOnly); err != nil {
			t.Fatalf("create annotation-only pod: %v", err)
		}
		t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), annotatedOnly) })
		for _, c := range annotatedOnly.Spec.InitContainers {
			if strings.HasPrefix(c.Name, "muninn-") {
				t.Fatalf("annotation-only pod was injected: init container %q", c.Name)
			}
		}
		for _, v := range annotatedOnly.Spec.Volumes {
			if v.Name == "muninn-config" {
				t.Fatal("annotation-only pod was injected: volume muninn-config")
			}
		}

		eventually(t, 30*time.Second, func() bool {
			out, err := execInPod(cfg, clientset, e2eNamespace, injectPodName, "app", []string{"cat", "/etc/muninn/config.yaml"})
			return err == nil && strings.Contains(out, "LOG_LEVEL: info") && strings.Contains(out, "DISPLAY_NAME: E2E Test Namespace")
		}, "injected config file never appeared with the expected resolved values")

		// Drift: edit the source ConfigMap and confirm the sidecar rewrites
		// the file in place, with no Pod restart.
		patch := client.MergeFrom(cm.DeepCopy())
		cm.Data["DISPLAY_NAME"] = "E2E Test Namespace Updated"
		if err := k8sClient.Patch(context.Background(), cm, patch); err != nil {
			t.Fatalf("patch configmap for drift check: %v", err)
		}

		eventually(t, 30*time.Second, func() bool {
			out, err := execInPod(cfg, clientset, e2eNamespace, injectPodName, "app", []string{"cat", "/etc/muninn/config.yaml"})
			return err == nil && strings.Contains(out, "DISPLAY_NAME: E2E Test Namespace Updated")
		}, "sidecar did not rewrite the config file after ConfigMap drift")
	})
}

// repoRoot resolves the project root regardless of the test binary's cwd.
func repoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
}

// loadKubeConfig resolves the kubeconfig the same way kubectl does.
func loadKubeConfig() (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	overrides := &clientcmd.ConfigOverrides{}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
}

// runMake runs `make <target> [vars...]` from the project root, failing the
// test with the command's combined output on error. vars are Makefile
// variable overrides, e.g. "IMG=ghcr.io/garoze/muninn:local".
func runMake(t *testing.T, repoRoot, target string, vars ...string) {
	t.Helper()
	cmd := exec.Command("make", append([]string{target}, vars...)...)
	cmd.Dir = repoRoot
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("make %s failed: %v\n%s", target, err, out.String())
	}
}

// e2eImage splits MUNINN_E2E_IMAGE into the values the chart takes
// separately, falling back to the locally-loaded tag. The digest is what pins
// the build just pushed: under IfNotPresent a tag resolves to whatever the
// node cached under it first.
func e2eImage() (repo, tag, digest string) {
	ref := os.Getenv("MUNINN_E2E_IMAGE")
	if ref == "" {
		return localImageRepo, localImageTag, ""
	}
	return splitImageRef(ref)
}

// splitImageRef splits repo[:tag][@digest]. A reference with neither a tag
// nor a digest gets "latest", as a container runtime would resolve it.
func splitImageRef(ref string) (repo, tag, digest string) {
	if i := strings.LastIndex(ref, "@"); i >= 0 {
		ref, digest = ref[:i], ref[i+1:]
	}
	i := strings.LastIndex(ref, ":")
	if i < 0 || strings.Contains(ref[i+1:], "/") {
		if digest != "" {
			return ref, "", digest
		}
		return ref, "latest", ""
	}
	return ref[:i], ref[i+1:], digest
}

// helmDeploy runs `helm install` or `helm upgrade` for the chart against
// deployNamespace, pinning the locally-loaded image. The chart comes from
// the working tree, never the registry - proving what a consumer pulls from
// there is the nightly workflow's job, deliberately not this suite's. sets
// are additional --set overrides.
func helmDeploy(t *testing.T, repoRoot string, env []string, action string, sets ...string) {
	t.Helper()
	args := []string{action, helmRelease, chartutil.Path(t), "--namespace", deployNamespace}
	if action == "install" {
		// Nothing in the chart creates the namespace, and Helm writes the
		// release record into it before applying anything.
		args = append(args, "--create-namespace")
	}
	repo, tag, digest := e2eImage()
	args = append(args, "--set", "image.repository="+repo, "--set", "image.tag="+tag)
	if digest != "" {
		args = append(args, "--set", "image.digest="+digest)
	}
	for _, s := range sets {
		args = append(args, "--set", s)
	}
	runCmd(t, repoRoot, env, "helm", args...)
}

// waitForNamespaceGone blocks until namespace no longer exists, failing the
// test if it is still there at the deadline.
func waitForNamespaceGone(t *testing.T, k8sClient client.Client, namespace string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var ns corev1.Namespace
		if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: namespace}, &ns); err != nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("namespace %s still exists after %s, a previous release may not have finished terminating", namespace, timeout)
}

func helmUninstall(t *testing.T, repoRoot string, env []string) {
	t.Helper()
	runCmd(t, repoRoot, env, "helm", "uninstall", helmRelease,
		"--namespace", deployNamespace, "--ignore-not-found")
}

// waitForPodReady polls for a Pod matching labels in namespace to reach
// Ready, returning its name. Returns "" on timeout.
func waitForPodReady(t *testing.T, k8sClient client.Client, namespace string, timeout time.Duration, labels client.MatchingLabels) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var pods corev1.PodList
		if err := k8sClient.List(context.Background(), &pods,
			client.InNamespace(namespace),
			labels,
		); err == nil {
			for _, p := range pods.Items {
				for _, cond := range p.Status.Conditions {
					if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
						return p.Name
					}
				}
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return ""
}

// certManagerInstalled reports whether the cert-manager namespace exists -
// an external prerequisite this repo doesn't install (see README).
func certManagerInstalled(k8sClient client.Client) bool {
	var ns corev1.Namespace
	err := k8sClient.Get(context.Background(), client.ObjectKey{Name: "cert-manager"}, &ns)
	return err == nil
}

// scopeWebhookToNamespace patches the MutatingWebhookConfiguration to only
// intercept Pod creates in namespace. Retries on conflict because
// cert-manager's cainjector concurrently patches the same object to
// populate the CA bundle.
func scopeWebhookToNamespace(t *testing.T, k8sClient client.Client, namespace string) {
	t.Helper()

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var webhookCfg admissionregistrationv1.MutatingWebhookConfiguration
		if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: "muninn-webhook"}, &webhookCfg); err != nil {
			return err
		}

		for i := range webhookCfg.Webhooks {
			webhookCfg.Webhooks[i].NamespaceSelector = &metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/metadata.name": namespace},
			}
		}

		return k8sClient.Update(context.Background(), &webhookCfg)
	})
	if err != nil {
		t.Fatalf("scope MutatingWebhookConfiguration to %s: %v", namespace, err)
	}
}

// execInPod runs cmd in container of the Pod named podName, returning
// combined stdout.
func execInPod(cfg *rest.Config, clientset *kubernetes.Clientset, namespace, podName, container string, cmd []string) (string, error) {
	req := clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Namespace(namespace).
		Name(podName).
		SubResource("exec")
	req.VersionedParams(&corev1.PodExecOptions{
		Container: container,
		Command:   cmd,
		Stdout:    true,
		Stderr:    true,
	}, k8sscheme.ParameterCodec)

	executor, err := remotecommand.NewSPDYExecutor(cfg, http.MethodPost, req.URL())
	if err != nil {
		return "", fmt.Errorf("new SPDY executor: %w", err)
	}

	var stdout, stderr bytes.Buffer
	if err := executor.StreamWithContext(context.Background(), remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		return "", fmt.Errorf("%w: stderr=%s", err, stderr.String())
	}

	return stdout.String(), nil
}

// checkNotImagePullError skips with a clearer hint when the Pod isn't Ready
// because the image isn't loaded into the node's containerd store. The
// localImage tag has no published counterpart, so a pull failure means the
// local load never happened rather than a registry problem.
func checkNotImagePullError(t *testing.T, k8sClient client.Client, namespace string) {
	t.Helper()
	var pods corev1.PodList
	if err := k8sClient.List(context.Background(), &pods,
		client.InNamespace(namespace),
		client.MatchingLabels{"app": "muninn"},
	); err != nil {
		return
	}
	for _, p := range pods.Items {
		for _, cs := range p.Status.ContainerStatuses {
			if cs.State.Waiting == nil {
				continue
			}
			switch cs.State.Waiting.Reason {
			case "ErrImagePull", "ImagePullBackOff":
				t.Skip("image not loaded into the node's containerd store - run `make image load` first")
			}
		}
	}
}

// startPortForward opens a port-forward to podName via client-go directly,
// so lifecycle/shutdown is reliable to manage rather than driving a
// `kubectl port-forward` subprocess.
func startPortForward(
	t *testing.T,
	cfg *rest.Config,
	namespace, podName string,
	localPort, podPort int,
	stopCh, readyCh chan struct{},
) <-chan error {
	t.Helper()

	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("new clientset: %v", err)
	}

	req := clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Namespace(namespace).
		Name(podName).
		SubResource("portforward")

	transport, upgrader, err := spdy.RoundTripperFor(cfg)
	if err != nil {
		t.Fatalf("spdy round tripper: %v", err)
	}
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, req.URL())

	pf, err := portforward.New(
		dialer,
		[]string{fmt.Sprintf("%d:%d", localPort, podPort)},
		stopCh, readyCh,
		io.Discard, io.Discard,
	)
	if err != nil {
		t.Fatalf("new port forwarder: %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- pf.ForwardPorts()
	}()
	return errCh
}

func eventually(t *testing.T, timeout time.Duration, condition func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal(msg)
}
