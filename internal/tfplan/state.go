package tfplan

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	tfjson "github.com/hashicorp/terraform-json"
)

// State is the terraprism view model built from a decoded
// `terraform show -json` (or `tofu show -json`) payload for the current
// state -- `show -json` run without a plan file argument, or with a
// state file path.
//
// Each Resource reuses the plan view model: its Attributes tree is built
// by the same buildAttribute walk a plan uses, with before == after, so
// every node comes out ActionNoOp and internal/tui can render it with
// the same foldable tree code the plan view uses.
type State struct {
	FormatVersion    string
	TerraformVersion string

	// Resources lists every managed resource and data source in the
	// state, root module first, then child modules depth-first, in the
	// order terraform reports them.
	Resources []Resource
}

// DataSourceCount returns how many of Resources are data sources.
func (s *State) DataSourceCount() int {
	n := 0
	for _, r := range s.Resources {
		if r.IsDataSource {
			n++
		}
	}
	return n
}

// TaintedCount returns how many of Resources are marked tainted.
func (s *State) TaintedCount() int {
	n := 0
	for _, r := range s.Resources {
		if r.Tainted {
			n++
		}
	}
	return n
}

// ModuleCount returns the number of distinct non-root modules that own
// at least one resource.
func (s *State) ModuleCount() int {
	seen := make(map[string]bool)
	for _, r := range s.Resources {
		if r.ModuleAddress != "" {
			seen[r.ModuleAddress] = true
		}
	}
	return len(seen)
}

// DecodeStateBytes decodes a `terraform show -json` state document.
// Numbers are decoded as json.Number to avoid precision loss on large
// integers (e.g. AWS account IDs), the same way DecodeBytes does for a
// plan. An empty state (no values at all, which is what `show -json`
// prints when nothing has been applied yet) decodes to a State with no
// Resources rather than an error.
func DecodeStateBytes(raw []byte) (*State, error) {
	var tfState tfjson.State
	tfState.UseJSONNumber(true)
	if err := json.Unmarshal(raw, &tfState); err != nil {
		return nil, fmt.Errorf("decoding terraform state JSON: %w", err)
	}

	out := &State{
		FormatVersion:    tfState.FormatVersion,
		TerraformVersion: tfState.TerraformVersion,
	}
	if tfState.Values == nil || tfState.Values.RootModule == nil {
		return out, nil
	}

	var walk func(mod *tfjson.StateModule) error
	walk = func(mod *tfjson.StateModule) error {
		for _, sr := range mod.Resources {
			if sr == nil {
				continue
			}
			res, err := convertStateResource(sr, mod.Address)
			if err != nil {
				return err
			}
			out.Resources = append(out.Resources, res)
		}
		for _, child := range mod.ChildModules {
			if child == nil {
				continue
			}
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(tfState.Values.RootModule); err != nil {
		return nil, err
	}
	return out, nil
}

// convertStateResource builds one Resource from a state entry. The
// resource's module address comes from the module it was found in, not
// the address prefix, since terraform reports it there authoritatively.
func convertStateResource(sr *tfjson.StateResource, moduleAddress string) (Resource, error) {
	sensitive, err := decodeSensitiveValues(sr.SensitiveValues)
	if err != nil {
		return Resource{}, fmt.Errorf("decoding sensitive_values for %s: %w", sr.Address, err)
	}

	values := sr.AttributeValues
	keys := unionKeys(values)
	attrs := make([]Attribute, 0, len(keys))
	for _, k := range keys {
		v := values[k]
		attrs = append(attrs, buildAttribute(k, k, v, v, true, true, nil, sensitive[k], sensitive[k]))
	}

	return Resource{
		Address:       sr.Address,
		Type:          sr.Type,
		Name:          sr.Name,
		ModuleAddress: moduleAddress,
		ProviderName:  sr.ProviderName,
		Action:        ActionNoOp,
		IsDataSource:  sr.Mode == tfjson.DataResourceMode,
		Tainted:       sr.Tainted,
		DeposedKey:    sr.DeposedKey,
		Attributes:    attrs,
	}, nil
}

// decodeSensitiveValues decodes a resource's sensitive_values mirror
// tree. It's a RawMessage in terraform-json (its shape depends on the
// resource schema), so it has to be decoded separately -- with
// UseNumber, so any numeric leaves stay comparable to the attribute
// values buildAttribute walks alongside it.
func decodeSensitiveValues(raw json.RawMessage) (map[string]interface{}, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var out map[string]interface{}
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// MatchesAddressFilter reports whether address is selected by filter the
// way `terraform state list <filter>` selects it: an exact match, or
// filter names a module or resource that address lives under (e.g.
// "module.vpc" matches "module.vpc.aws_subnet.a", and "aws_instance.web"
// matches "aws_instance.web[0]").
func MatchesAddressFilter(address, filter string) bool {
	if address == filter {
		return true
	}
	if !strings.HasPrefix(address, filter) {
		return false
	}
	next := address[len(filter)]
	return next == '.' || next == '['
}
