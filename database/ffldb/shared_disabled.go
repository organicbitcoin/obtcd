// Copyright (c) 2027 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build !obtcshared || (!darwin && !linux)

package ffldb

// Compile out read-view tracking and the shared checkpoint path entirely.
const sharedStorageBuild = false
