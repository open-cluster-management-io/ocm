package ekstoken

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

var fixedNow = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

func staticConfig(region string) aws.Config {
	return aws.Config{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", "session"),
	}
}

func decodeToken(t *testing.T, token string) *url.URL {
	t.Helper()
	if !strings.HasPrefix(token, TokenPrefix) {
		t.Fatalf("token %q does not start with %q", token, TokenPrefix)
	}
	encoded := strings.TrimPrefix(token, TokenPrefix)
	if strings.Contains(encoded, "=") {
		t.Fatalf("token must not contain base64 padding: %q", encoded)
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("token is not base64url: %v", err)
	}
	u, err := url.Parse(string(raw))
	if err != nil {
		t.Fatalf("token does not decode to a URL: %v", err)
	}
	return u
}

func TestGenerate(t *testing.T) {
	cases := []struct {
		name     string
		region   string
		wantHost string
	}{
		{name: "commercial", region: "us-west-2", wantHost: "sts.us-west-2.amazonaws.com"},
		{name: "china", region: "cn-north-1", wantHost: "sts.cn-north-1.amazonaws.com.cn"},
		{name: "govcloud", region: "us-gov-west-1", wantHost: "sts.us-gov-west-1.amazonaws.com"},
		{name: "iso", region: "us-iso-east-1", wantHost: "sts.us-iso-east-1.c2s.ic.gov"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			token, err := Generate(context.Background(), staticConfig(c.region), "hub", "", func() time.Time { return fixedNow })
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !token.Expiration.Equal(fixedNow.Add(14 * time.Minute)) {
				t.Errorf("expected expiration %v, got %v", fixedNow.Add(14*time.Minute), token.Expiration)
			}

			u := decodeToken(t, token.Token)
			if u.Scheme != "https" || u.Host != c.wantHost {
				t.Errorf("expected https://%s, got %s://%s", c.wantHost, u.Scheme, u.Host)
			}
			q := u.Query()
			for k, want := range map[string]string{
				"Action":               "GetCallerIdentity",
				"Version":              "2011-06-15",
				"X-Amz-Expires":        "60",
				"X-Amz-Algorithm":      "AWS4-HMAC-SHA256",
				"X-Amz-SignedHeaders":  "host;x-k8s-aws-id",
				"X-Amz-Security-Token": "session",
			} {
				if got := q.Get(k); got != want {
					t.Errorf("query %s: expected %q, got %q", k, want, got)
				}
			}
			if !strings.Contains(q.Get("X-Amz-Credential"), "/"+c.region+"/sts/aws4_request") {
				t.Errorf("credential scope is not for %s/sts: %q", c.region, q.Get("X-Amz-Credential"))
			}
			if q.Get("X-Amz-Signature") == "" {
				t.Errorf("missing X-Amz-Signature")
			}
			// The cluster binding must be a signed header, not a query parameter.
			if q.Has(ClusterIDHeader) {
				t.Errorf("%s must not be hoisted into the query string", ClusterIDHeader)
			}
		})
	}
}

func TestGenerateRequiresClusterName(t *testing.T) {
	if _, err := Generate(context.Background(), staticConfig("us-west-2"), "", "", nil); err == nil {
		t.Fatal("expected an error for an empty cluster name")
	}
}

func TestGenerateAssumesRole(t *testing.T) {
	const roleARN = "arn:aws:iam::123456789012:role/ocm-hub-abc"

	var form url.Values
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ = url.ParseQuery(string(body))
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprintf(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleResult>
    <Credentials>
      <AccessKeyId>ASIAASSUMED</AccessKeyId>
      <SecretAccessKey>assumed-secret</SecretAccessKey>
      <SessionToken>assumed-session</SessionToken>
      <Expiration>%s</Expiration>
    </Credentials>
    <AssumedRoleUser>
      <Arn>arn:aws:sts::123456789012:assumed-role/ocm-hub-abc/EKSGetTokenAuth</Arn>
      <AssumedRoleId>AROAEXAMPLE:EKSGetTokenAuth</AssumedRoleId>
    </AssumedRoleUser>
  </AssumeRoleResult>
</AssumeRoleResponse>`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	}))
	defer sts.Close()

	cfg := staticConfig("us-west-2")
	cfg.BaseEndpoint = aws.String(sts.URL)

	token, err := Generate(context.Background(), cfg, "hub", roleARN, func() time.Time { return fixedNow })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if form.Get("Action") != "AssumeRole" || form.Get("RoleArn") != roleARN || form.Get("RoleSessionName") != RoleSessionName {
		t.Errorf("unexpected AssumeRole request: %v", form)
	}

	q := decodeToken(t, token.Token).Query()
	if !strings.HasPrefix(q.Get("X-Amz-Credential"), "ASIAASSUMED/") {
		t.Errorf("token was not signed with the assumed role credentials: %q", q.Get("X-Amz-Credential"))
	}
	if q.Get("X-Amz-Security-Token") != "assumed-session" {
		t.Errorf("token does not carry the assumed role session token: %q", q.Get("X-Amz-Security-Token"))
	}
}

func TestGenerateAssumeRoleDenied(t *testing.T) {
	const roleARN = "arn:aws:iam::123456789012:role/ocm-hub-denied"
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code>`+
			`<Message>not authorized to perform: sts:AssumeRole</Message></Error></ErrorResponse>`)
	}))
	defer sts.Close()

	cfg := staticConfig("us-west-2")
	cfg.BaseEndpoint = aws.String(sts.URL)
	cfg.RetryMaxAttempts = 1

	_, err := Generate(context.Background(), cfg, "hub", roleARN, nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), roleARN) || !strings.Contains(err.Error(), "AccessDenied") {
		t.Errorf("error should name the role and the STS error code, got: %v", err)
	}
}

func TestExecCredential(t *testing.T) {
	token := &Token{Token: "k8s-aws-v1.abc", Expiration: fixedNow.Add(14 * time.Minute)}

	cases := []struct {
		name           string
		execInfo       string
		wantAPIVersion string
		wantErr        bool
	}{
		{name: "no exec info", wantAPIVersion: "client.authentication.k8s.io/v1beta1"},
		{
			name:           "v1beta1",
			execInfo:       `{"apiVersion":"client.authentication.k8s.io/v1beta1","kind":"ExecCredential","spec":{"interactive":false}}`,
			wantAPIVersion: "client.authentication.k8s.io/v1beta1",
		},
		{
			name:           "v1",
			execInfo:       `{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","spec":{"interactive":false}}`,
			wantAPIVersion: "client.authentication.k8s.io/v1",
		},
		{name: "unsupported", execInfo: `{"apiVersion":"client.authentication.k8s.io/v1alpha1"}`, wantErr: true},
		{name: "malformed", execInfo: `{`, wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := ExecCredential(token, c.execInfo)
			if c.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %s", out)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			got := struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
				Status     struct {
					Token               string `json:"token"`
					ExpirationTimestamp string `json:"expirationTimestamp"`
				} `json:"status"`
			}{}
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("output is not JSON: %v", err)
			}
			if got.APIVersion != c.wantAPIVersion || got.Kind != "ExecCredential" {
				t.Errorf("unexpected type meta: %s", out)
			}
			if got.Status.Token != token.Token || got.Status.ExpirationTimestamp != "2026-12-14T10:14:00Z" {
				t.Errorf("unexpected status: %s", out)
			}
		})
	}
}
