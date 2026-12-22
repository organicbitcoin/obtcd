// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package mempool

import (
	"errors"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestRejectCodeChainRules(t *testing.T) {
	for _, tc := range []struct {
		code   blockchain.ErrorCode
		reject wire.RejectCode
	}{
		{blockchain.ErrDuplicateBlock, wire.RejectDuplicate},
		{blockchain.ErrBlockVersionTooOld, wire.RejectObsolete},
		{blockchain.ErrCheckpointTimeTooOld, wire.RejectCheckpoint},
		{blockchain.ErrDifficultyTooLow, wire.RejectCheckpoint},
		{blockchain.ErrBadCheckpoint, wire.RejectCheckpoint},
		{blockchain.ErrForkTooOld, wire.RejectCheckpoint},
		{blockchain.ErrTimeTooOld, wire.RejectInvalid},
		{blockchain.ErrDuplicateTx, wire.RejectInvalid},
	} {
		t.Run(tc.code.String(), func(t *testing.T) {
			cause := blockchain.RuleError{ErrorCode: tc.code, Description: "block rule"}
			rule := chainRuleError(cause)
			for _, err := range []error{cause, rule, &cause, &rule,
				fmt.Errorf("process block: %w", rule),
				RuleError{Err: fmt.Errorf("validate: %w", cause)},
			} {
				code, found := extractRejectCode(err)
				require.True(t, found, "%T", err)
				require.Equal(t, tc.reject, code)
				rejected, reason := ErrToRejectErr(err)
				require.Equal(t, code, rejected)
				require.Equal(t, err.Error(), reason)
			}
			var underlying blockchain.RuleError
			require.ErrorAs(t, fmt.Errorf("input: %w", rule), &underlying)
			require.Equal(t, cause, underlying)
		})
	}
}

func TestRejectCodePolicyRules(t *testing.T) {
	for _, reject := range []wire.RejectCode{
		wire.RejectMalformed, wire.RejectInvalid, wire.RejectObsolete,
		wire.RejectDuplicate, wire.RejectNonstandard, wire.RejectDust,
		wire.RejectInsufficientFee, wire.RejectCheckpoint,
	} {
		t.Run(reject.String(), func(t *testing.T) {
			rule := txRuleError(reject, "transaction rule")
			cause := rule.Err.(TxRuleError)
			for _, err := range []error{cause, rule, &cause, &rule,
				fmt.Errorf("admission: %w", rule),
				RuleError{Err: fmt.Errorf("check inputs: %w", &cause)},
				errors.Join(errors.New("batch"), rule),
			} {
				code, reason := ErrToRejectErr(err)
				require.Equal(t, reject, code, "%T", err)
				require.Equal(t, err.Error(), reason)
			}
			require.ErrorIs(t, fmt.Errorf("tx: %w", rule), cause)
		})
	}
}

func TestRejectCodeFallback(t *testing.T) {
	for _, tc := range []struct {
		err    error
		reason string
	}{
		{nil, "rejected"},
		{RuleError{}, "rejected: <nil>"},
		{errors.New("database busy"), "rejected: database busy"},
		{RuleError{Err: errors.New("unknown")}, "rejected: unknown"},
	} {
		code, found := extractRejectCode(tc.err)
		require.False(t, found)
		require.Equal(t, wire.RejectInvalid, code)
		code, reason := ErrToRejectErr(tc.err)
		require.Equal(t, wire.RejectInvalid, code)
		require.Equal(t, tc.reason, reason)
	}
}
