package manager

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/getan/golder/internal/privatepath"
)

type orphanReceipt struct {
	WorkerID string `json:"worker_id"`
	Instance string `json:"instance"`
	Endpoint string `json:"endpoint"`
	Reason   string `json:"reason"`
	Exited   bool   `json:"exited"`
}

// RecordOrphanReceipt is written by the workspace daemon to a separate,
// private mailbox, never directly into a live manager's task journal. The
// manager reconciles it under its own writer lock on reopen or refresh.
func RecordOrphanReceipt(root, workerID, instance, endpoint string, exited bool) error {
	return recordShutdownReceipt(root, workerID, instance, endpoint, "owner_exited", exited)
}

// RecordShutdownReceipt makes normal shutdown crash-consistent too. It uses a
// separate reason so recovery never mistakes a deliberate stop for a crash.
func RecordShutdownReceipt(root, workerID, instance, endpoint string, exited bool) error {
	return recordShutdownReceipt(root, workerID, instance, endpoint, "worker_stopped", exited)
}

func recordShutdownReceipt(root, workerID, instance, endpoint, reason string, exited bool) error {
	if root == "" || workerID == "" || instance == "" || endpoint == "" {
		return errors.New("manager: incomplete orphan receipt")
	}
	dir := filepath.Join(root, "orphan-receipts")
	if err := privatepath.EnsureDir(dir); err != nil {
		return err
	}
	phase := "cancelled"
	if exited {
		phase = "exited"
	}
	sum := sha256.Sum256([]byte(endpoint))
	path := filepath.Join(dir, fmt.Sprintf("%x-%s.json", sum[:16], phase))
	f, err := os.CreateTemp(dir, ".receipt-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(orphanReceipt{WorkerID: workerID, Instance: instance, Endpoint: endpoint, Reason: reason, Exited: exited}); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// ReconcileOrphanReceipts changes only the exact registered instance and its
// active attempts. Finished reviews and all evidence remain intact.
func (m *Manager) ReconcileOrphanReceipts(ctx context.Context) error {
	dir := filepath.Join(m.root, "orphan-receipts")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("manager: session closed")
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := privatepath.ReadFile(path, 0o600, 4096)
		if err != nil {
			return err
		}
		var receipt orphanReceipt
		if err := json.Unmarshal(data, &receipt); err != nil || receipt.WorkerID == "" || receipt.Instance == "" || receipt.Endpoint == "" || (receipt.Reason != "owner_exited" && receipt.Reason != "worker_stopped") {
			return fmt.Errorf("manager: invalid orphan receipt %s", entry.Name())
		}
		worker, ok := m.registry.Get(receipt.WorkerID)
		if ok && worker.WorkerInstance == receipt.Instance && worker.GWPSocket == receipt.Endpoint {
			if err := m.blockUnsettledWorkerTasksLocked(worker.ID, receipt.Instance, receipt.Reason); err != nil {
				return err
			}
			if receipt.Exited {
				worker.Status, worker.Reason = WorkerStopped, WorkerReasonProcessExited
				if err := m.registry.Upsert(ctx, worker); err != nil {
					return err
				}
			}
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
