// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

// Package version records the toolchain and official SDK baseline for trpc-a2a-go/v3.
package version

import officiala2a "github.com/a2aproject/a2a-go/v2/a2a"

const (
	// OfficialSDKModule is the pinned official A2A Go SDK module path.
	OfficialSDKModule = "github.com/a2aproject/a2a-go/v2"
	// SDKVersion is the pinned official A2A Go SDK version.
	SDKVersion = "v2.5.0"
	// GoVersion is the Go toolchain baseline for the v3 module.
	GoVersion = "1.25"
)

// ProtocolVersion is derived from the official SDK rather than hardcoded.
var ProtocolVersion = string(officiala2a.Version)
