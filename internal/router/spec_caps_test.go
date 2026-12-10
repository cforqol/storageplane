// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/cforqol/storageplane/internal/caps"
)

// The Remote.capabilities schema names exactly the flags the gateway emits,
// and every one is required.
func TestSpecCapabilitiesMatchTheGateway(t *testing.T) {
	data, err := os.ReadFile("../../docs/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string `yaml:"required"`
				Properties map[string]struct {
					Required   []string       `yaml:"required"`
					Properties map[string]any `yaml:"properties"`
				} `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	remote := doc.Components.Schemas["Remote"]
	spec := remote.Properties["capabilities"]
	var emitted map[string]bool
	raw, _ := json.Marshal(caps.Capabilities{})
	if err := json.Unmarshal(raw, &emitted); err != nil {
		t.Fatal(err)
	}
	var props, want []string
	for k := range spec.Properties {
		props = append(props, k)
	}
	for k := range emitted {
		want = append(want, k)
	}
	sort.Strings(props)
	sort.Strings(want)
	sort.Strings(spec.Required)
	if strings.Join(props, ",") != strings.Join(want, ",") || strings.Join(spec.Required, ",") != strings.Join(want, ",") {
		t.Errorf("spec properties %v, required %v; the gateway emits %v", props, spec.Required, want)
	}
	if !strings.Contains(strings.Join(remote.Required, ","), "capabilities") {
		t.Errorf("Remote requires %v, want capabilities", remote.Required)
	}
}
