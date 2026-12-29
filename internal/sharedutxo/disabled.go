// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build !obtcshared || (!darwin && !linux)

package sharedutxo

import "github.com/btcsuite/btcd/database"

func Active(database.Tx) bool { return false }

func Managed(database.DB) bool { return false }
