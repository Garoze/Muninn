package webhook

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"go.uber.org/zap"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/garoze/muninn/internal/app"
	"github.com/garoze/muninn/internal/config"
	"github.com/garoze/muninn/internal/observability"
)

// Handler serves the mutating webhook's /mutate endpoint.
type Handler struct {
	log     *zap.Logger
	cfg     *config.Config
	metrics *observability.Metrics
	svc     *app.DiscoveryService
	client  client.Client
}

func NewHandler(log *zap.Logger, cfg *config.Config, metrics *observability.Metrics, svc *app.DiscoveryService, c client.Client) *Handler {
	return &Handler{log: log.Named("webhook"), cfg: cfg, metrics: metrics, svc: svc, client: c}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	outcome := "allowed"
	defer func() {
		h.metrics.WebhookRequestsTotal.WithLabelValues(outcome).Inc()
		h.metrics.WebhookRequestDuration.WithLabelValues(outcome).Observe(time.Since(start).Seconds())
	}()

	var review admissionv1.AdmissionReview
	if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
		outcome = "error"
		h.log.Error("failed to decode AdmissionReview",
			zap.Error(err),
		)
		http.Error(w, "invalid AdmissionReview", http.StatusBadRequest)
		return
	}

	if review.Request == nil {
		outcome = "error"
		http.Error(w, "AdmissionReview.Request is nil", http.StatusBadRequest)
		return
	}

	resp := &admissionv1.AdmissionResponse{
		UID:     review.Request.UID,
		Allowed: true,
	}

	// The registration selects on the opt-in label, so every request here is
	// for a Pod that asked for injection, and each failure below denies it
	// rather than admitting it without its configuration.
	var pod corev1.Pod
	if err := json.Unmarshal(review.Request.Object.Raw, &pod); err != nil {
		h.log.Error("failed to decode Pod from AdmissionRequest, denying admission",
			zap.Error(err),
		)
		outcome = h.deny(w, &review, resp, "cannot decode the Pod: "+err.Error())
		return
	}
	if ShouldInject(&pod) {
		// A replica stays out of the Service until its cache has synced, so this
		// is a startup race, and the Pod's controller retries the denied create.
		if !h.svc.Cache.IsSynced() {
			h.log.Warn("webhook's own config cache not yet synced, denying admission",
				zap.String("namespace", review.Request.Namespace),
			)
			outcome = h.deny(w, &review, resp, "the webhook's configuration cache has not synced yet")
			return
		}

		// A resolution that failed is indistinguishable from an empty one at this
		// point: admitting would start the Pod with no configuration and, where
		// its namespace carries secret references, no secrets mount.
		resolved, err := resolvedValues(r, h.svc, review.Request.Namespace)
		if err != nil {
			h.log.Error("failed to resolve namespace configuration, denying admission",
				zap.String("namespace", review.Request.Namespace),
				zap.Error(err),
			)
			outcome = h.deny(w, &review, resp, err.Error())
			return
		}

		refs := ExtractSecretRefs(resolved, h.log)
		dryRun := review.Request.DryRun != nil && *review.Request.DryRun

		// A SecretProviderClass the webhook could not provision or validate is a
		// secret reference Muninn cannot stand behind.
		if len(refs) > 0 {
			if err := ReconcileSecretProviderClass(r.Context(), h.client, h.cfg, review.Request.Namespace, refs, dryRun); err != nil {
				h.log.Error("failed to reconcile SecretProviderClass, denying admission",
					zap.String("namespace", review.Request.Namespace),
					zap.Error(err),
				)
				outcome = h.deny(w, &review, resp, err.Error())
				return
			}
		}

		ops := BuildPatch(&pod, review.Request.Namespace, h.cfg, refs)
		if len(ops) > 0 {
			patchBytes, err := json.Marshal(ops)
			if err != nil {
				outcome = "error"
				h.log.Error("failed to marshal patch",
					zap.Error(err),
				)
				http.Error(w, "failed to build patch", http.StatusInternalServerError)
				return
			}

			h.metrics.WebhookInjectionsTotal.Inc()

			patchType := admissionv1.PatchTypeJSONPatch
			resp.Patch = patchBytes
			resp.PatchType = &patchType

			h.log.Info("injecting config volume/containers",
				zap.String("namespace", review.Request.Namespace),
				zap.String("pod", pod.GetName()),
				zap.Int("ops", len(ops)),
			)

		}
	}

	if err := writeAdmissionReview(w, &review, resp); err != nil {
		outcome = "error"
		h.log.Error("failed to encode AdmissionReview response", zap.Error(err))
	}
}

// deny refuses the request. Its outcome is "denied", not "error": a correct
// refusal, kept apart from webhook malfunctions in WebhookRequestsTotal.
func (h *Handler) deny(w http.ResponseWriter, review *admissionv1.AdmissionReview, resp *admissionv1.AdmissionResponse, msg string) string {
	resp.Allowed = false
	resp.Result = &metav1.Status{Message: msg}
	if err := writeAdmissionReview(w, review, resp); err != nil {
		h.log.Error("failed to encode AdmissionReview response", zap.Error(err))
		return "error"
	}
	return "denied"
}

// writeAdmissionReview encodes resp as the response to review's request.
func writeAdmissionReview(w http.ResponseWriter, review *admissionv1.AdmissionReview, resp *admissionv1.AdmissionResponse) error {
	out := &admissionv1.AdmissionReview{
		TypeMeta: review.TypeMeta,
		Response: resp,
	}

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(out)
}

// resolvedValues resolves a namespace's configuration against the webhook's
// own in-process cache - no gRPC call to server, see docs/design.md. An
// unconfigured namespace (no ConfigMap yet) is a normal case and yields an
// empty map; any other failure is returned, because the caller cannot tell an
// empty configuration from one it failed to read, and the two lead to
// different Pods.
func resolvedValues(r *http.Request, svc *app.DiscoveryService, namespace string) (map[string]any, error) {
	results, _, err := svc.Resolve(r.Context(), namespace)
	if err != nil && !errors.Is(err, app.ErrNamespaceNotFound) {
		return nil, err
	}

	out := make(map[string]any, len(results))
	for _, res := range results {
		out[res.Key] = res.Value
	}

	return out, nil
}
