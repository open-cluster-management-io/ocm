package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRunRequiresFlags(t *testing.T) {
	cases := [][]string{
		{},
		{"--region", "us-west-2"},
		{"--cluster-name", "hub"},
		{"--unknown"},
	}
	for _, args := range cases {
		out := &bytes.Buffer{}
		if err := run(context.Background(), args, "", out); err == nil {
			t.Errorf("args %v: expected an error", args)
		}
		if out.Len() != 0 {
			t.Errorf("args %v: nothing should be written to stdout on error, got %q", args, out.String())
		}
	}
}

func TestRunWritesExecCredential(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_CONFIG_FILE", "/dev/null")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")

	out := &bytes.Buffer{}
	err := run(context.Background(), []string{"--region", "us-west-2", "--cluster-name", "hub"},
		`{"apiVersion":"client.authentication.k8s.io/v1"}`, out)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out.String(), `"apiVersion":"client.authentication.k8s.io/v1"`) ||
		!strings.Contains(out.String(), `"token":"k8s-aws-v1.`) {
		t.Errorf("unexpected output: %s", out.String())
	}
}
