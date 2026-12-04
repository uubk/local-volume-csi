// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"sync/atomic"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// countingValidator delegates every call to inner unconditionally -- it
// never changes an admission decision -- while counting how many times
// each method was actually invoked.
type countingValidator struct {
	inner admission.CustomValidator

	creates atomic.Int64
	updates atomic.Int64
	deletes atomic.Int64
}

var _ admission.CustomValidator = (*countingValidator)(nil)

func (c *countingValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	c.creates.Add(1)
	return c.inner.ValidateCreate(ctx, obj)
}

func (c *countingValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	c.updates.Add(1)
	return c.inner.ValidateUpdate(ctx, oldObj, newObj)
}

func (c *countingValidator) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	c.deletes.Add(1)
	return c.inner.ValidateDelete(ctx, obj)
}
