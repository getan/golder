package resourceguard

import (
	"context"
	"os"
	"runtime"
	"testing"
)

func TestSystemSamplerObservesItsOwnProcess(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("platform sampler is not implemented")
	}
	sampler := NewSystemSampler()
	processes, err := sampler.Processes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var own Process
	for _, p := range processes {
		if p.PID == os.Getpid() {
			own = p
			break
		}
	}
	if own.PID == 0 || own.Start == 0 {
		t.Fatalf("current process has no stable identity: %+v", own)
	}
	lookedUp, exists, err := sampler.Lookup(context.Background(), own.PID)
	if err != nil || !exists || lookedUp.Identity != own.Identity {
		t.Fatalf("current process lookup = %+v, %t, %v", lookedUp, exists, err)
	}
	used, err := sampler.Resident(context.Background(), own.Identity)
	if err != nil || used == 0 {
		t.Fatalf("current process memory = %d, %v", used, err)
	}
	wrong := own.Identity
	wrong.Start++
	if _, err := sampler.Resident(context.Background(), wrong); err == nil {
		t.Fatal("a reused PID identity was accepted")
	}
	host, err := sampler.Host(context.Background())
	if err != nil || host.Total == 0 || host.Available > host.Total {
		t.Fatalf("host sample = %+v, %v", host, err)
	}
}
