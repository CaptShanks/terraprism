package foldtree

import "testing"

func TestFuzzyMatch(t *testing.T) {
	tests := []struct {
		text   string
		query  string
		expect bool
	}{
		{"aws_lambda_function.example", "lambda", true},
		{"aws_lambda_function.example", "lmbda", true},
		{"aws_lambda_function.example", "lam", true},
		{"aws_instance.main", "inst", true},
		{"aws_instance.main", "ai", true},
		{"module.foo.aws_s3_bucket.bar", "s3", true},
		{"module.foo.aws_s3_bucket.bar", "s3b", true},
		{"aws_instance.main", "xyz", false},
		{"lambda", "lmbda", true},
		{"lambda", "lmbdx", false},
		{"", "a", false},
		{"abc", "", true},
	}
	for _, tt := range tests {
		got := FuzzyMatch(tt.text, tt.query)
		if got != tt.expect {
			t.Errorf("FuzzyMatch(%q, %q) = %v, want %v", tt.text, tt.query, got, tt.expect)
		}
	}
}

func TestSubstringMatch(t *testing.T) {
	t.Parallel()
	tests := []struct {
		text, query string
		want        bool
	}{
		{"aws_kms_key.main", "kms", true},
		{"aws_kms_key.main", "KMS", true},
		// Scattered letters must not match: over a long ARN, a
		// subsequence match accepts nearly every resource.
		{"arn:aws:iam::123:role/k8s-mgmt-svc", "kms", false},
		{"aws_instance.main", "", true},
		{"", "a", false},
	}
	for _, tt := range tests {
		if got := SubstringMatch(tt.text, tt.query); got != tt.want {
			t.Errorf("SubstringMatch(%q, %q) = %v, want %v", tt.text, tt.query, got, tt.want)
		}
	}
}
