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

// Agents write these exact arguments into the hub kubeconfig secret (see
// BuildKubeConfigFromTemplate in pkg/registration/register/aws_irsa), and secrets
// outlive the agent that wrote them. If this test needs changing, old secrets break.
func TestFlagsWrittenByAgentsStillParse(t *testing.T) {
	args := []string{
		"--region", "us-west-2",
		"--cluster-name", "hub",
		"--role-arn", "arn:aws:iam::123456789012:role/ocm-hub-abc",
	}
	o, err := parseFlags(args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := options{region: "us-west-2", clusterName: "hub", roleARN: "arn:aws:iam::123456789012:role/ocm-hub-abc"}
	if o != want {
		t.Errorf("got %+v, want %+v", o, want)
	}
}
