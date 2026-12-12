package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/OmniTrustILM/cbom-repository/internal/store"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout, os.Getenv)
	stop()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer, getenv func(string) string) error {
	flags := flag.NewFlagSet("cbom-migrate", flag.ContinueOnError)
	flags.SetOutput(out)
	apply := flags.Bool("apply", false, "Copy missing objects; the default verifies without writing")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	source, err := bucketConfig(getenv, "SOURCE_S3_")
	if err != nil {
		return err
	}
	target, err := bucketConfig(getenv, "TARGET_S3_")
	if err != nil {
		return err
	}
	if source.Endpoint == target.Endpoint {
		return errors.New("source and target must use separate S3 endpoints")
	}
	if source.AccessKey == target.AccessKey && source.SecretKey == target.SecretKey {
		return errors.New("source and target must use separate S3 credentials")
	}
	result, err := store.Migrate(ctx, source, target, *apply)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "verified source_bucket=%q target_bucket=%q objects=%d copied=%d snapshot=%x\n",
		source.Bucket, target.Bucket, result.Objects, result.Copied, result.Snapshot)
	return err
}

func bucketConfig(getenv func(string) string, prefix string) (store.Config, error) {
	cfg := store.Config{
		Endpoint:     strings.TrimSpace(getenv(prefix + "ENDPOINT")),
		Region:       strings.TrimSpace(getenv(prefix + "REGION")),
		Bucket:       strings.TrimSpace(getenv(prefix + "BUCKET")),
		AccessKey:    getenv(prefix + "ACCESS_KEY"),
		SecretKey:    getenv(prefix + "SECRET_KEY"),
		UsePathStyle: true,
	}
	if cfg.Endpoint == "" || cfg.Region == "" || cfg.Bucket == "" ||
		strings.TrimSpace(cfg.AccessKey) == "" || strings.TrimSpace(cfg.SecretKey) == "" {
		return store.Config{}, fmt.Errorf("%sENDPOINT, REGION, BUCKET, ACCESS_KEY and SECRET_KEY are required", prefix)
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil ||
		u.ForceQuery || u.RawQuery != "" || strings.Contains(cfg.Endpoint, "#") || (u.Path != "" && u.Path != "/") {
		return store.Config{}, fmt.Errorf("%sENDPOINT must be a direct HTTP(S) S3 endpoint", prefix)
	}
	u.Host = strings.ToLower(u.Host)
	cfg.Endpoint = strings.TrimSuffix(u.String(), "/")
	return cfg, nil
}
