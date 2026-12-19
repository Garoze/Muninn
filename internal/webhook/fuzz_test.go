package webhook

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"go.uber.org/zap"
	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/garoze/muninn/internal/config"
)

func FuzzServeHTTP(f *testing.F) {
	cfg := testSPCConfig(config.SecretSPCModeCreate)
	c := fake.NewClientBuilder().WithScheme(testSPCScheme(f)).Build()
	h, _ := handlerWithSecretRef(f, cfg, "prod", c)

	labeled := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Labels: map[string]string{InjectLabel: "true"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example/app:latest"}}},
	}
	f.Add(admissionReviewBody(f, "with-refs", "prod", labeled))
	f.Add(admissionReviewBody(f, "without-refs", "other", labeled))
	f.Add(admissionReviewBodyDryRun(f, "dry-run", "prod", labeled, true))
	f.Add(admissionReviewBody(f, "unlabeled", "prod", freshPod()))
	f.Add([]byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"no-object"}}`))
	f.Add([]byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"bad-object","object":{"spec":1}}}`))
	f.Add([]byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview"}`))
	f.Add([]byte(`{`))

	f.Fuzz(func(t *testing.T, body []byte) {
		var in admissionv1.AdmissionReview
		decodeErr := json.NewDecoder(bytes.NewReader(body)).Decode(&in)

		rec := serve(h, body)
		if decodeErr != nil || in.Request == nil {
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("got status %d for a body that is not an AdmissionReview request, want 400", rec.Code)
			}
			return
		}

		resp := decodeResponse(t, rec, &in)

		var pod corev1.Pod
		if err := json.Unmarshal(in.Request.Object.Raw, &pod); err != nil {
			if resp.Allowed {
				t.Fatalf("admitted a Pod it could not decode: %v", err)
			}
			return
		}

		// The registration's objectSelector already keeps these away; this is
		// the guarantee if that selector is ever wrong. Read from the label,
		// not ShouldInject, so a broken ShouldInject cannot vouch for itself.
		if pod.Labels[InjectLabel] != "true" {
			if !resp.Allowed || resp.Patch != nil {
				t.Fatalf("a Pod without the opt-in label was denied or patched: allowed=%t patch=%s", resp.Allowed, resp.Patch)
			}
			return
		}

		if !resp.Allowed || resp.Patch == nil {
			return
		}

		// Kubernetes re-invokes a mutating webhook after later mutations, and
		// that second call is the same request carrying this one's output.
		injected, err := json.Marshal(applyJSONPatch(t, &pod, resp.Patch))
		if err != nil {
			t.Fatalf("marshal injected pod: %v", err)
		}
		reinvoked := in
		req := *in.Request
		req.Object = runtime.RawExtension{Raw: injected}
		reinvoked.Request = &req
		body2, err := json.Marshal(&reinvoked)
		if err != nil {
			t.Fatalf("marshal re-invoked review: %v", err)
		}
		again := decodeResponse(t, serve(h, body2), &reinvoked)
		if !again.Allowed || again.Patch != nil {
			t.Fatalf("re-invocation on the injected Pod was denied or patched again: allowed=%t patch=%s", again.Allowed, again.Patch)
		}
	})
}

func FuzzBuildPatch(f *testing.F) {
	injected := applyOps(f, freshPod(), BuildPatch(freshPod(), "acme", testConfig(), nil))
	seeds := []*corev1.Pod{
		freshPod(),
		injected,
		{Spec: corev1.PodSpec{
			Volumes:        []corev1.Volume{{Name: "data"}},
			InitContainers: []corev1.Container{{Name: "migrate"}},
			Containers: []corev1.Container{
				{Name: "app", VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}},
				{Name: sidecarContainerName},
			},
		}},
	}
	for _, pod := range seeds {
		b, err := json.Marshal(pod)
		if err != nil {
			f.Fatalf("marshal seed: %v", err)
		}
		f.Add(b, "acme", false)
		f.Add(b, "acme", true)
	}
	f.Add([]byte(`{}`), "", false)

	f.Fuzz(func(t *testing.T, podJSON []byte, namespace string, withRefs bool) {
		var pod corev1.Pod
		if err := json.Unmarshal(podJSON, &pod); err != nil {
			return
		}

		var refs []SecretRef
		if withRefs {
			refs = []SecretRef{{Key: "db_password_ref", ObjectName: "db_password", Provider: "vault", Path: "secret/data/db"}}
		}

		before := pod.DeepCopy()
		ops := BuildPatch(&pod, namespace, testConfig(), refs)
		if !equality.Semantic.DeepEqual(before, &pod) {
			t.Fatal("BuildPatch modified the Pod it was given")
		}

		got := &pod
		if len(ops) > 0 {
			patch, err := json.Marshal(ops)
			if err != nil {
				t.Fatalf("marshal ops: %v", err)
			}
			got = applyJSONPatch(t, &pod, patch)
		}

		if len(got.Spec.Containers) != len(pod.Spec.Containers) {
			t.Fatalf("containers: got %d, want the Pod's own %d", len(got.Spec.Containers), len(pod.Spec.Containers))
		}
		for i := range pod.Spec.Containers {
			if got.Spec.Containers[i].Name != pod.Spec.Containers[i].Name {
				t.Fatalf("container %d: got %q, want %q", i, got.Spec.Containers[i].Name, pod.Spec.Containers[i].Name)
			}
		}

		wantVolumes := []string{volumeName}
		if withRefs {
			wantVolumes = append(wantVolumes, csiVolumeName)
		}
		for _, name := range wantVolumes {
			if !hasVolume(got.Spec.Volumes, name) {
				t.Fatalf("volume %q missing after injection", name)
			}
		}
		for _, name := range []string{initContainerName, sidecarContainerName} {
			if !hasContainer(got.Spec.InitContainers, name) {
				t.Fatalf("init container %q missing after injection", name)
			}
		}
		for _, ctr := range got.Spec.Containers {
			if ctr.Name == initContainerName || ctr.Name == sidecarContainerName {
				continue
			}
			for _, name := range wantVolumes {
				if !hasVolumeMount(ctr.VolumeMounts, name) {
					t.Fatalf("container %q does not mount %q", ctr.Name, name)
				}
			}
		}

		if again := BuildPatch(got, namespace, testConfig(), refs); len(again) != 0 {
			t.Fatalf("second pass over the injected Pod produced ops: %+v", again)
		}
	})
}

// Keys outside ConfigMap key syntax are skipped: the API server rejects them
// before they can reach the cache.
func FuzzExtractSecretRefs(f *testing.F) {
	f.Add("db_password_ref", "vault://secret/data/prod/db", "db_password_key", "password")
	f.Add("_ref", "vault://secret/data/x", "x_key", "")
	f.Add("._ref", "vault://secret/data/x", "._key", "k")
	f.Add("api_ref", "aws://secret/x", "api_key", "k")
	f.Add("token_ref", "vault:/secret/x", "token_key", "")

	f.Fuzz(func(t *testing.T, k1, v1, k2, v2 string) {
		resolved := map[string]any{}
		for _, kv := range [][2]string{{k1, v1}, {k2, v2}} {
			if len(validation.IsConfigMapKey(kv[0])) > 0 {
				return
			}
			resolved[kv[0]] = kv[1]
		}

		refs := ExtractSecretRefs(resolved, zap.NewNop())

		if !sort.SliceIsSorted(refs, func(i, j int) bool { return refs[i].Key < refs[j].Key }) {
			t.Fatalf("refs not sorted by key: %+v", refs)
		}

		extracted := make(map[string]bool, len(refs))
		for _, r := range refs {
			extracted[r.Key] = true
			if !usableFileName(r.ObjectName) {
				t.Fatalf("object name %q cannot be a mounted file name", r.ObjectName)
			}
			if r.Key != r.ObjectName+RefKeySuffix {
				t.Fatalf("key %q does not derive object name %q", r.Key, r.ObjectName)
			}
			if !providers[r.Provider] {
				t.Fatalf("unknown provider %q extracted", r.Provider)
			}
			if resolved[r.Key] != r.Provider+"://"+r.Path {
				t.Fatalf("ref %+v does not reproduce its value %q", r, resolved[r.Key])
			}
			if want, _ := resolved[r.ObjectName+secretKeySuffix].(string); r.SecretKey != want {
				t.Fatalf("secret key: got %q, want %q", r.SecretKey, want)
			}
		}

		for k, v := range resolved {
			name, isRef := strings.CutSuffix(k, RefKeySuffix)
			if isRef && strings.HasPrefix(v.(string), "vault://") && usableFileName(name) && !extracted[k] {
				t.Fatalf("valid reference %q=%q was dropped", k, v)
			}
		}
	})
}

func serve(h *Handler, body []byte) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader(body)))
	return rec
}

// decodeResponse checks what the API server requires of any answer to req.
func decodeResponse(t *testing.T, rec *httptest.ResponseRecorder, req *admissionv1.AdmissionReview) *admissionv1.AdmissionResponse {
	t.Helper()

	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200: %s", rec.Code, rec.Body)
	}
	var out admissionv1.AdmissionReview
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("response is not an AdmissionReview: %v", err)
	}
	if out.APIVersion != req.APIVersion || out.Kind != req.Kind {
		t.Fatalf("response is %s/%s, request was %s/%s", out.APIVersion, out.Kind, req.APIVersion, req.Kind)
	}
	resp := out.Response
	if resp == nil {
		t.Fatal("response carries no AdmissionResponse")
	}
	if resp.UID != req.Request.UID {
		t.Fatalf("response UID %q, request UID %q", resp.UID, req.Request.UID)
	}
	if !resp.Allowed && (resp.Patch != nil || resp.Result == nil || resp.Result.Message == "") {
		t.Fatalf("a denial must carry a reason and no patch: result=%+v patch=%s", resp.Result, resp.Patch)
	}
	if resp.Patch != nil && (resp.PatchType == nil || *resp.PatchType != admissionv1.PatchTypeJSONPatch) {
		t.Fatalf("patch without PatchType JSONPatch: %s", resp.Patch)
	}
	return resp
}

// applyJSONPatch applies patch the way the API server does: to its own
// encoding of the object, with the same JSON Patch library.
func applyJSONPatch(t *testing.T, pod *corev1.Pod, patch []byte) *corev1.Pod {
	t.Helper()

	doc, err := json.Marshal(pod)
	if err != nil {
		t.Fatalf("marshal pod: %v", err)
	}
	p, err := jsonpatch.DecodePatch(patch)
	if err != nil {
		t.Fatalf("not a JSON Patch: %v\n%s", err, patch)
	}
	patched, err := p.Apply(doc)
	if err != nil {
		t.Fatalf("patch does not apply to the Pod: %v\npatch: %s\npod: %s", err, patch, doc)
	}
	var out corev1.Pod
	if err := json.Unmarshal(patched, &out); err != nil {
		t.Fatalf("patched Pod does not decode: %v", err)
	}
	return &out
}

func usableFileName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "/")
}

func hasVolume(vols []corev1.Volume, name string) bool {
	for _, v := range vols {
		if v.Name == name {
			return true
		}
	}
	return false
}

func hasContainer(containers []corev1.Container, name string) bool {
	for _, c := range containers {
		if c.Name == name {
			return true
		}
	}
	return false
}

func hasVolumeMount(mounts []corev1.VolumeMount, name string) bool {
	for _, m := range mounts {
		if m.Name == name {
			return true
		}
	}
	return false
}
