// SPDX-License-Identifier: Apache-2.0
package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudbase/garm-provider-incus/config"
	"github.com/lxc/incus/v7/shared/api"
)

func TestRetirementAdmissionRequiresBothEnds(t *testing.T) {
	// Reuse a captured generation. Either missing endpoint must stop before
	// the call to create an instance, even on a previously healthy server.
	p := &Incus{cfg: &config.Incus{}}
	args := api.InstancesPost{}
	ctx := context.Background()
	if err := p.admit(ctx, args); err != nil {
		t.Fatal(err)
	}
	args.Config = map[string]string{generationKey: strings.Split(observedLeaves[0], ".")[0]}
	if err := p.admit(ctx, args); err == nil || !strings.Contains(err.Error(), "owner-helper") {
		t.Fatal("missing transport admitted")
	}
	p.cfg.RetirementHelper = t.TempDir()
	delete(args.Config, generationKey)
	if err := p.admit(ctx, args); err == nil || !strings.Contains(err.Error(), "controller-generation") {
		t.Fatal("missing controller admitted")
	}
	if err := checkAdmission(nil, nil); err == nil {
		t.Fatal("missing owner response admitted")
	}
}
