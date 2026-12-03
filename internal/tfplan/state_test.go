package tfplan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func loadStateFixture(t *testing.T, name string) *State {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	st, err := DecodeStateBytes(raw)
	if err != nil {
		t.Fatalf("DecodeStateBytes: %v", err)
	}
	return st
}

func findStateResource(t *testing.T, st *State, address string) Resource {
	t.Helper()
	for _, r := range st.Resources {
		if r.Address == address {
			return r
		}
	}
	t.Fatalf("resource %q not found in state", address)
	return Resource{}
}

func TestDecodeStateWalksChildModulesInOrder(t *testing.T) {
	t.Parallel()
	st := loadStateFixture(t, "state_basic.json")

	want := []string{
		"aws_s3_bucket.logs",
		"data.aws_caller_identity.current",
		"aws_instance.web[0]",
		"module.db.aws_db_instance.main",
		"module.db.module.replica.aws_db_instance.replica",
	}
	if len(st.Resources) != len(want) {
		t.Fatalf("got %d resources, want %d", len(st.Resources), len(want))
	}
	for i, addr := range want {
		if st.Resources[i].Address != addr {
			t.Errorf("Resources[%d] = %q, want %q", i, st.Resources[i].Address, addr)
		}
	}
	if st.TerraformVersion != "1.9.5" {
		t.Errorf("TerraformVersion = %q", st.TerraformVersion)
	}
}

func TestDecodeStateResourceMetadata(t *testing.T) {
	t.Parallel()
	st := loadStateFixture(t, "state_basic.json")

	tests := []struct {
		address    string
		module     string
		dataSource bool
		tainted    bool
		deposed    string
	}{
		{"aws_s3_bucket.logs", "", false, false, ""},
		{"data.aws_caller_identity.current", "", true, false, ""},
		{"aws_instance.web[0]", "", false, true, ""},
		{"module.db.aws_db_instance.main", "module.db", false, false, ""},
		{"module.db.module.replica.aws_db_instance.replica", "module.db.module.replica", false, false, "00000001"},
	}
	for _, tt := range tests {
		t.Run(tt.address, func(t *testing.T) {
			t.Parallel()
			r := findStateResource(t, st, tt.address)
			if r.ModuleAddress != tt.module {
				t.Errorf("ModuleAddress = %q, want %q", r.ModuleAddress, tt.module)
			}
			if r.IsDataSource != tt.dataSource {
				t.Errorf("IsDataSource = %v, want %v", r.IsDataSource, tt.dataSource)
			}
			if r.Tainted != tt.tainted {
				t.Errorf("Tainted = %v, want %v", r.Tainted, tt.tainted)
			}
			if r.DeposedKey != tt.deposed {
				t.Errorf("DeposedKey = %q, want %q", r.DeposedKey, tt.deposed)
			}
			if r.Action != ActionNoOp {
				t.Errorf("Action = %q, want no-op", r.Action)
			}
		})
	}

	if got := st.DataSourceCount(); got != 1 {
		t.Errorf("DataSourceCount = %d, want 1", got)
	}
	if got := st.TaintedCount(); got != 1 {
		t.Errorf("TaintedCount = %d, want 1", got)
	}
	if got := st.ModuleCount(); got != 2 {
		t.Errorf("ModuleCount = %d, want 2", got)
	}
}

func TestDecodeStateAttributesAreUnchangedValues(t *testing.T) {
	t.Parallel()
	st := loadStateFixture(t, "state_basic.json")
	r := findStateResource(t, st, "aws_s3_bucket.logs")

	var walk func(attrs []Attribute)
	walk = func(attrs []Attribute) {
		for _, a := range attrs {
			if a.Action != ActionNoOp {
				t.Errorf("attribute %q has Action %q, want no-op", a.Path, a.Action)
			}
			walk(a.Children)
		}
	}
	walk(r.Attributes)

	tags := findAttr(t, r.Attributes, "tags")
	if tags.Kind != KindMap || len(tags.Children) != 1 {
		t.Fatalf("tags = %+v, want a map with one child", tags)
	}
	if tags.Children[0].New != "prod" {
		t.Errorf("tags.Environment = %v, want prod", tags.Children[0].New)
	}
}

// A large integer like an AWS account or owner ID must survive decoding
// exactly rather than being rounded through float64.
func TestDecodeStateKeepsLargeIntegersExact(t *testing.T) {
	t.Parallel()
	st := loadStateFixture(t, "state_basic.json")
	r := findStateResource(t, st, "aws_s3_bucket.logs")

	owner := findAttr(t, r.Attributes, "owner_id")
	n, ok := owner.New.(json.Number)
	if !ok {
		t.Fatalf("owner_id is %T, want json.Number", owner.New)
	}
	if n.String() != "123456789012345678" {
		t.Errorf("owner_id = %s, want 123456789012345678", n)
	}
}

func TestDecodeStateMarksSensitiveValues(t *testing.T) {
	t.Parallel()
	st := loadStateFixture(t, "state_basic.json")
	r := findStateResource(t, st, "module.db.aws_db_instance.main")

	if !findAttr(t, r.Attributes, "password").Sensitive {
		t.Error("password should be sensitive")
	}
	if findAttr(t, r.Attributes, "identifier").Sensitive {
		t.Error("identifier should not be sensitive")
	}
	conn := findAttr(t, r.Attributes, "connection")
	if !findAttr(t, conn.Children, "token").Sensitive {
		t.Error("connection.token should be sensitive")
	}
	if findAttr(t, conn.Children, "host").Sensitive {
		t.Error("connection.host should not be sensitive")
	}
}

func TestDecodeStateEmptyStateHasNoResources(t *testing.T) {
	t.Parallel()
	st := loadStateFixture(t, "state_empty.json")
	if len(st.Resources) != 0 {
		t.Errorf("got %d resources, want 0", len(st.Resources))
	}
}

func TestDecodeStateRejectsInvalidJSON(t *testing.T) {
	t.Parallel()
	if _, err := DecodeStateBytes([]byte("not json")); err == nil {
		t.Fatal("expected an error for invalid JSON")
	}
}

func TestMatchesAddressFilter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		address, filter string
		want            bool
	}{
		{"aws_instance.web", "aws_instance.web", true},
		{"aws_instance.web[0]", "aws_instance.web", true},
		{"module.vpc.aws_subnet.a", "module.vpc", true},
		{"module.vpc2.aws_subnet.a", "module.vpc", false},
		{"aws_instance.webserver", "aws_instance.web", false},
		{"aws_instance.web", "module.vpc", false},
	}
	for _, tt := range tests {
		t.Run(tt.address+"_"+tt.filter, func(t *testing.T) {
			t.Parallel()
			if got := MatchesAddressFilter(tt.address, tt.filter); got != tt.want {
				t.Errorf("MatchesAddressFilter(%q, %q) = %v, want %v", tt.address, tt.filter, got, tt.want)
			}
		})
	}
}
