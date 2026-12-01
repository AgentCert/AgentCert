package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/minio/madmin-go/v3"
)

func TestPolicyAlreadyAttached(t *testing.T) {
	if !policyAlreadyAttached(madmin.ErrorResponse{Code: "XMinioAdminPolicyChangeAlreadyApplied"}) {
		t.Fatal("an already attached policy should be accepted")
	}
	if !policyAlreadyAttached(fmt.Errorf("attach: %w", madmin.ErrorResponse{Code: "XMinioAdminPolicyChangeAlreadyApplied"})) {
		t.Fatal("a wrapped already attached policy error should be accepted")
	}
	for _, err := range []error{errors.New("policy failure"), madmin.ErrorResponse{Code: "XMinioAdminNoSuchPolicy"}} {
		if policyAlreadyAttached(err) {
			t.Fatalf("unexpectedly accepted error: %v", err)
		}
	}
}

func TestPolicyOnlyAllowsDedicatedBucketObjects(t *testing.T) {
	data, err := policyForBucket("ace-run-logs")
	if err != nil {
		t.Fatal(err)
	}
	var policy struct {
		Statement []struct {
			Action   []string `json:"Action"`
			Resource []string `json:"Resource"`
		} `json:"Statement"`
	}
	if err := json.Unmarshal(data, &policy); err != nil {
		t.Fatal(err)
	}
	if len(policy.Statement) != 1 || len(policy.Statement[0].Resource) != 1 ||
		policy.Statement[0].Resource[0] != "arn:aws:s3:::ace-run-logs/*" {
		t.Fatalf("unexpected policy scope: %s", data)
	}
	if len(policy.Statement[0].Action) != 3 {
		t.Fatalf("unexpected policy actions: %s", data)
	}
}
