// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"bytes"
	"context"
	"fmt"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// CABundleReconciler keeps our own ValidatingWebhookConfiguration's
// caBundle equal to the CA we serve under.
type CABundleReconciler struct {
	Client     client.Client
	ConfigName string
	CA         []byte
}

func (r *CABundleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Name != r.ConfigName {
		return ctrl.Result{}, nil
	}

	var cfg admissionv1.ValidatingWebhookConfiguration
	switch err := r.Client.Get(ctx, client.ObjectKey{Name: r.ConfigName}, &cfg); {
	case apierrors.IsNotFound(err):
		// Break-glass, or not installed yet. Either way: not ours to make.
		log.FromContext(ctx).Info(
			"ValidatingWebhookConfiguration is absent; not creating it (break-glass)",
			"name", r.ConfigName)
		return ctrl.Result{}, nil
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("reading webhook configuration %q: %w", r.ConfigName, err)
	}

	changed := false
	for i := range cfg.Webhooks {
		if !bytes.Equal(cfg.Webhooks[i].ClientConfig.CABundle, r.CA) {
			cfg.Webhooks[i].ClientConfig.CABundle = r.CA
			changed = true
		}
	}
	if !changed {
		return ctrl.Result{}, nil
	}

	if err := r.Client.Update(ctx, &cfg); err != nil {
		return ctrl.Result{}, fmt.Errorf("updating caBundle on %q: %w", r.ConfigName, err)
	}
	log.FromContext(ctx).Info("updated caBundle", "name", r.ConfigName, "webhooks", len(cfg.Webhooks))
	return ctrl.Result{}, nil
}

func (r *CABundleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&admissionv1.ValidatingWebhookConfiguration{}).
		Named("cabundle").
		Complete(r)
}
