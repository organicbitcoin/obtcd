package mempool

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
)

func TestAcceptancePreviewPreservesFreeRelay(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := h.CreateSignedTx(outputs, 1, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	pool := h.txPool

	// Admit one transaction, then make the limit visible to the next
	// request. Previews must see the current usage without changing it.
	pool.cfg.Policy.FreeTxRelayLimit = float64(GetTxVirtualSize(tx)) / 20_000
	for i := 0; i < 2; i++ {
		result, err := pool.CheckMempoolAcceptance(tx)
		if err != nil || len(result.MissingParents) > 0 {
			t.Fatalf("preview %d: %v", i, err)
		}
	}
	if pool.Count() != 0 || pool.freeRelay.total != 0 || pool.freeRelay.lastUnix != 0 {
		t.Fatal("preview modified the mempool or free relay usage")
	}
	if _, err := pool.ProcessTransaction(tx, false, true, 0); err != nil {
		t.Fatalf("admission after preview: %v", err)
	}
	pool.RemoveTransaction(tx, false)
	total, when := pool.freeRelay.total, pool.freeRelay.lastUnix
	if total != float64(GetTxVirtualSize(tx)) || when == 0 {
		t.Fatal("admission did not record relay usage")
	}
	if _, err := pool.CheckMempoolAcceptance(tx); err == nil {
		t.Fatal("preview ignored existing relay usage")
	}
	if pool.freeRelay.total != total || pool.freeRelay.lastUnix != when {
		t.Fatal("rejected preview modified relay usage")
	}
}

func TestConcurrentAcceptancePreviews(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := h.CreateSignedTx(outputs, 1, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	const count = 8
	start := make(chan struct{})
	done := make(chan error, count)
	for i := 0; i < count; i++ {
		candidate := btcutil.NewTx(tx.MsgTx().Copy())
		go func() {
			<-start
			_, err := h.txPool.CheckMempoolAcceptance(candidate)
			done <- err
		}()
	}
	close(start)
	for i := 0; i < count; i++ {
		if err := <-done; err != nil {
			t.Errorf("concurrent preview: %v", err)
		}
	}
	if h.txPool.freeRelay.total != 0 || h.txPool.freeRelay.lastUnix != 0 {
		t.Fatal("concurrent previews counted as submissions")
	}
}
