package cpuminer

import "testing"

func TestRapidWorkerChanges(t *testing.T) {
	m := New(&Config{ConnectedCount: func() int32 { return 0 }})
	m.SetNumWorkers(1)
	m.Start()
	defer m.Stop()
	// The controller can still be launching its initial workers or
	// applying a previous update when the next call arrives.
	for i := 0; i < 6; i++ {
		m.SetNumWorkers(2)
		m.SetNumWorkers(1)
	}
	m.SetNumWorkers(0)
	if m.IsMining() || m.NumWorkers() != 0 {
		t.Fatal("worker count or mining state not reset by stop")
	}
}
