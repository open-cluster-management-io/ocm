// eks-token is the client-go exec credential plugin the awsirsa registration driver writes
// into the hub kubeconfig. It replaces `aws eks get-token`, so agent pods no longer need
// the AWS CLI.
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

func run(ctx context.Context, args []string, execInfo string, out io.Writer) error {
	flags := flag.NewFlagSet("eks-token", flag.ContinueOnError)
	region := flags.String("region", "", "AWS region of the EKS cluster (required)")
	clusterName := flags.String("cluster-name", "", "name of the EKS cluster (required)")
	roleARN := flags.String("role-arn", "", "IAM role to assume before generating the token")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *region == "" || *clusterName == "" {
		return fmt.Errorf("--region and --cluster-name are required")
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(*region))
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}
	token, err := ekstoken.Generate(ctx, cfg, *clusterName, *roleARN, time.Now)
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
