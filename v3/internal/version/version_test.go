// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package version

import (
	"testing"

	officiala2a "github.com/a2aproject/a2a-go/v2/a2a"
)

func TestBaselineConstants(t *testing.T) {
	if OfficialSDKModule != "github.com/a2aproject/a2a-go/v2" {
		t.Fatalf("unexpected OfficialSDKModule: %q", OfficialSDKModule)
	}
	if SDKVersion != "v2.5.0" {
		t.Fatalf("unexpected SDKVersion: %q", SDKVersion)
	}
	if GoVersion != "1.25" {
		t.Fatalf("unexpected GoVersion: %q", GoVersion)
	}
	if ProtocolVersion == "" {
		t.Fatal("ProtocolVersion must not be empty")
	}
	if ProtocolVersion != string(officiala2a.Version) {
		t.Fatalf("ProtocolVersion = %q, want %q", ProtocolVersion, string(officiala2a.Version))
	}
}
