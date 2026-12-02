// runlog-bootstrap provisions ACE's isolated log bucket and credentials.
// It runs as an init container with MinIO root credentials. The log storage
// client uses dedicated credentials after this command exits.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/minio/madmin-go/v3"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/lifecycle"
)

const defaultBucketQuota = uint64(2 << 30)

func env(name string) (string, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return value, nil
}

func policyForBucket(bucket string) ([]byte, error) {
	return json.Marshal(map[string]interface{}{
		"Version": "2012-10-17",
		"Statement": []map[string]interface{}{{
			"Effect":   "Allow",
			"Action":   []string{"s3:GetObject", "s3:PutObject", "s3:DeleteObject"},
			"Resource": []string{"arn:aws:s3:::" + bucket + "/*"},
		}},
	})
}

func policyAlreadyAttached(err error) bool {
	var response madmin.ErrorResponse
	return errors.As(err, &response) && response.Code == "XMinioAdminPolicyChangeAlreadyApplied"
}

func bootstrap(ctx context.Context) error {
	endpoint, err := env("ACE_RUN_LOGS_S3_ENDPOINT")
	if err != nil {
		return err
	}
	bucket, err := env("ACE_RUN_LOGS_S3_BUCKET")
	if err != nil {
		return err
	}
	if bucket == "langfuse" {
		return errors.New("run logs must use a bucket separate from Langfuse")
	}
	accessKey, err := env("ACE_RUN_LOGS_S3_ACCESS_KEY")
	if err != nil {
		return err
	}
	secretKey, err := env("ACE_RUN_LOGS_S3_SECRET_KEY")
	if err != nil {
		return err
	}
	rootUser, err := env("MINIO_ROOT_USER")
	if err != nil {
		return err
	}
	rootPassword, err := env("MINIO_ROOT_PASSWORD")
	if err != nil {
		return err
	}
	if accessKey == rootUser || secretKey == rootPassword {
		return errors.New("run log credentials must differ from MinIO root credentials")
	}
	useSSL, err := strconv.ParseBool(defaultValue("ACE_RUN_LOGS_S3_USE_SSL", "false"))
	if err != nil {
		return fmt.Errorf("invalid ACE_RUN_LOGS_S3_USE_SSL: %w", err)
	}
	retentionDays, err := strconv.Atoi(defaultValue("ACE_RUN_LOGS_RETENTION_DAYS", "7"))
	if err != nil || retentionDays < 1 || retentionDays > 3650 {
		return errors.New("ACE_RUN_LOGS_RETENTION_DAYS must be between 1 and 3650")
	}
	quotaBytes, err := strconv.ParseUint(defaultValue("ACE_RUN_LOGS_MAX_BUCKET_BYTES", "2147483648"), 10, 64)
	if err != nil || quotaBytes == 0 {
		return errors.New("ACE_RUN_LOGS_MAX_BUCKET_BYTES must be a positive number of bytes")
	}
	rootCredentials := credentials.NewStaticV4(rootUser, rootPassword, "")
	client, err := minio.New(endpoint, &minio.Options{Creds: rootCredentials, Secure: useSSL})
	if err != nil {
		return fmt.Errorf("connect MinIO: %w", err)
	}
	admin, err := madmin.NewWithOptions(endpoint, &madmin.Options{Creds: rootCredentials, Secure: useSSL})
	if err != nil {
		return fmt.Errorf("connect MinIO admin API: %w", err)
	}
	for {
		exists, checkErr := client.BucketExists(ctx, bucket)
		if checkErr == nil {
			if !exists {
				if err := client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
					// Another bootstrap can create the same bucket concurrently.
					if exists, checkErr = client.BucketExists(ctx, bucket); checkErr != nil || !exists {
						return fmt.Errorf("create run log bucket: %w", err)
					}
				}
			}
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for MinIO: %w", checkErr)
		case <-time.After(2 * time.Second):
		}
	}
	// Metadata expires after retentionDays; keep objects one extra day to avoid
	// returning a dangling metadata record while MinIO performs expiration.
	if err := client.SetBucketLifecycle(ctx, bucket, &lifecycle.Configuration{Rules: []lifecycle.Rule{{
		ID: "ace-run-logs-expiry", Status: "Enabled",
		Expiration: lifecycle.Expiration{Days: lifecycle.ExpirationDays(retentionDays + 1)},
	}}}); err != nil {
		return fmt.Errorf("set run log retention: %w", err)
	}
	if err := admin.SetBucketQuota(ctx, bucket, &madmin.BucketQuota{Size: quotaBytes, Type: madmin.HardQuota}); err != nil {
		return fmt.Errorf("set run log bucket quota: %w", err)
	}
	policy, err := policyForBucket(bucket)
	if err != nil {
		return err
	}
	const policyName = "ace-run-logs-read-write"
	if err := admin.AddCannedPolicy(ctx, policyName, policy); err != nil {
		return fmt.Errorf("set run log user policy: %w", err)
	}
	if err := admin.AddUser(ctx, accessKey, secretKey); err != nil {
		return fmt.Errorf("set run log user: %w", err)
	}
	if _, err := admin.AttachPolicy(ctx, madmin.PolicyAssociationReq{Policies: []string{policyName}, User: accessKey}); err != nil && !policyAlreadyAttached(err) {
		return fmt.Errorf("attach run log user policy: %w", err)
	}
	log.Printf("run log bucket ready: %s (retention %d days, quota %d bytes)", bucket, retentionDays, quotaBytes)
	return nil
}

func defaultValue(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := bootstrap(ctx); err != nil {
		log.Fatal(err)
	}
}
