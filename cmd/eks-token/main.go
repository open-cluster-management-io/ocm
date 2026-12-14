// eks-token is the client-go exec credential plugin the awsirsa registration driver writes
// into the hub kubeconfig. It replaces `aws eks get-token`, so agent pods no longer need
// the AWS CLI.
//
// The flags are a compatibility contract: agents write them into the hub kubeconfig
// secret, which outlives the agent version that wrote it. Never rename or remove a
// flag; add new ones as optional. TestFlagsWrittenByAgentsStillParse pins this.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"

	"open-cluster-management.io/ocm/pkg/registration/register/aws_irsa/ekstoken"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Getenv("KUBERNETES_EXEC_INFO"), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "eks-token: %v\n", err)
		os.Exit(1)
	}
}

type options struct {
	region      string
	clusterName string
	roleARN     string
}

func parseFlags(args []string) (options, error) {
	var o options
	flags := flag.NewFlagSet("eks-token", flag.ContinueOnError)
	flags.StringVar(&o.region, "region", "", "AWS region of the EKS cluster (required)")
	flags.StringVar(&o.clusterName, "cluster-name", "", "name of the EKS cluster (required)")
	flags.StringVar(&o.roleARN, "role-arn", "", "IAM role to assume before generating the token")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if o.region == "" || o.clusterName == "" {
		return o, fmt.Errorf("--region and --cluster-name are required")
	}
	return o, nil
}

func run(ctx context.Context, args []string, execInfo string, out io.Writer) error {
	o, err := parseFlags(args)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(o.region))
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}
	token, err := ekstoken.Generate(ctx, cfg, o.clusterName, o.roleARN, time.Now)
	if err != nil {
		return err
	}
	cred, err := ekstoken.ExecCredential(token, execInfo)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(cred))
	return err
}
