package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/OmniTrustILM/cbom-repository/internal/env"
	"github.com/OmniTrustILM/cbom-repository/internal/service"
	"github.com/OmniTrustILM/cbom-repository/internal/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const chartMinIOProfile = "chart-minio"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout, waitForRewrite, store.NewS3Client)
	stop()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(
	ctx context.Context,
	args []string,
	out io.Writer,
	wait func(context.Context, time.Duration) error,
	newClient func(context.Context, store.Config) (*s3.Client, error),
) error {
	options, err := parseOptions(args, out)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	cfg, err := env.NewStore()
	if err != nil {
		return err
	}
	if options.apply && !validMinIOEndpoint(cfg.Endpoint) {
		return errors.New("chart-minio apply requires a custom MinIO URL in APP_S3_ENDPOINT")
	}
	client, err := newClient(ctx, cfg)
	if err != nil {
		return errors.New("cannot configure S3 client")
	}
	if options.apply {
		if err := verifyMinIO(ctx, client, cfg.Bucket); err != nil {
			return err
		}
	}
	recount := service.NewRecount(store.NewRecount(cfg.Bucket, client))
	inventory, err := recount.Inventory(ctx)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "inventory candidates=%d current=%d other=%d skipped=%d\n",
		len(inventory.Candidates), inventory.Current, inventory.Other, inventory.Skipped); err != nil {
		return fmt.Errorf("cannot write inventory output: %w", err)
	}
	if !options.apply {
		return nil
	}

	return applyRecount(ctx, out, recount, inventory, options, wait)
}

type recountOptions struct {
	apply       bool
	interval    time.Duration
	maxBOMBytes int64
}

func parseOptions(args []string, out io.Writer) (recountOptions, error) {
	flags := flag.NewFlagSet("cbom-recount", flag.ContinueOnError)
	flags.SetOutput(out)
	apply := flags.Bool("apply", false, "Rewrite legacy statistics on the selected storage profile")
	dryRun := flags.Bool("dry-run", false, "Inventory legacy statistics without writing (default)")
	profile := flags.String("storage-profile", "", "With --apply, attest the deployment matches the chart-minio profile")
	rate := flags.Float64("max-rewrites-per-second", 1, "Maximum number of rewrite attempts per second")
	maxBOMBytes := flags.Int64("max-bom-bytes", service.DefaultRecountMaxBOMBytes, "Maximum CBOM bytes to decode with --apply")
	if err := flags.Parse(args); err != nil {
		return recountOptions{}, err
	}
	maxBOMBytesSet := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "max-bom-bytes" {
			maxBOMBytesSet = true
		}
	})
	switch {
	case flags.NArg() != 0:
		return recountOptions{}, errors.New("unexpected positional arguments")
	case *apply && *dryRun:
		return recountOptions{}, errors.New("--apply and --dry-run are mutually exclusive")
	case *apply && *profile != chartMinIOProfile:
		return recountOptions{}, errors.New("apply requires --storage-profile=chart-minio")
	case !*apply && *profile != "":
		return recountOptions{}, errors.New("--storage-profile requires --apply")
	case !*apply && maxBOMBytesSet:
		return recountOptions{}, errors.New("--max-bom-bytes requires --apply")
	case *maxBOMBytes <= 0:
		return recountOptions{}, errors.New("--max-bom-bytes must be positive")
	}
	interval := math.Ceil(float64(time.Second) / *rate)
	if *rate <= 0 || math.IsNaN(*rate) || interval < 1 || interval >= math.Exp2(63) {
		return recountOptions{}, errors.New("--max-rewrites-per-second must be positive, finite and representable as a rewrite interval")
	}
	return recountOptions{apply: *apply, interval: time.Duration(interval), maxBOMBytes: *maxBOMBytes}, nil
}

func validMinIOEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
		u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(endpoint, "#") {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	for _, domain := range []string{"amazonaws.com", "amazonaws.com.cn", "api.aws"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return false
		}
	}
	return true
}

func verifyMinIO(ctx context.Context, client *s3.Client, bucket string) error {
	head, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("cannot verify MinIO bucket access")
	}
	response, ok := awsmiddleware.GetRawResponse(head.ResultMetadata).(*smithyhttp.Response)
	if !ok || response == nil || !strings.EqualFold(response.Header.Get("Server"), "MinIO") {
		return errors.New("chart-minio apply requires an endpoint that identifies itself as MinIO")
	}
	return nil
}

func applyRecount(
	ctx context.Context,
	out io.Writer,
	recount service.Recount,
	inventory service.RecountInventory,
	options recountOptions,
	wait func(context.Context, time.Duration) error,
) error {
	if _, err := fmt.Fprintln(out,
		"WARNING — every rewritten object will reappear in every consumer's next GET /v1/bom run"); err != nil {
		return fmt.Errorf("cannot write warning output: %w", err)
	}
	first := true
	result, err := recount.ApplyWithOptions(ctx, inventory, service.RecountApplyOptions{
		Profile:     store.RecountMinIO,
		MaxBOMBytes: options.maxBOMBytes,
		BeforeCopy: func(ctx context.Context) error {
			if first {
				first = false
				return ctx.Err()
			}
			return wait(ctx, options.interval)
		},
	})
	if _, outputErr := fmt.Fprintf(out, "apply rewritten=%d skipped=%d failed=%d unprocessed=%d\n",
		result.Rewritten, result.Skipped, result.Failed, result.Unprocessed); outputErr != nil {
		return errors.Join(err, fmt.Errorf("cannot write apply output: %w", outputErr))
	}
	return err
}

func waitForRewrite(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
