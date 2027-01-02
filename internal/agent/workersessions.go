package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// WorkerRecord says which Conversation a worker task belongs to. It is kept beside
// the task's session file, where the worker cannot change it.
type WorkerRecord struct {
	TaskID         string      `json:"task_id"`
	Profile        string      `json:"profile"`
	ConversationID string      `json:"conversation_id"`
	Owner          string      `json:"owner"`
	Runs           []time.Time `json:"runs"`
}

// WorkerSessionFile returns the path of the session file of a worker task.
func WorkerSessionFile(dir, taskID string) string { return filepath.Join(dir, taskID+".jsonl") }

func workerRecordFile(dir, taskID string) string { return filepath.Join(dir, taskID+".json") }

// LoadWorkerRecord returns an error that is fs.ErrNotExist when there is no such task.
func LoadWorkerRecord(dir, taskID string) (WorkerRecord, error) {
	var rec WorkerRecord
	if !IsWorkerTaskID(taskID) {
		return rec, fmt.Errorf("%q is not a worker task ID: %w", taskID, fs.ErrNotExist)
	}
	raw, err := os.ReadFile(workerRecordFile(dir, taskID))
	if err != nil {
		return rec, err
	}
	return rec, json.Unmarshal(raw, &rec)
}

func SaveWorkerRecord(dir string, rec WorkerRecord) error {
	if !IsWorkerTaskID(rec.TaskID) {
		return fmt.Errorf("%q is not a worker task ID", rec.TaskID)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	return replaceFile(workerRecordFile(dir, rec.TaskID), raw, 0o640)
}

// WorkerSessionOwners maps the session file of every worker task to its Conversation.
func WorkerSessionOwners(dir string) map[string]string {
	owners := make(map[string]string)
	for _, rec := range workerRecords(dir) {
		owners[WorkerSessionFile(dir, rec.TaskID)] = rec.ConversationID
	}
	return owners
}

// RemoveWorkerSessions deletes what workers did for a Conversation in runs that
// began from from up to, but not including, to. A zero time sets no limit.
func RemoveWorkerSessions(dir, conversationID string, from, to time.Time) error {
	var errs []error
	for _, rec := range workerRecords(dir) {
		if rec.ConversationID != conversationID || !slices.ContainsFunc(rec.Runs, func(at time.Time) bool {
			return !at.Before(from) && (to.IsZero() || at.Before(to))
		}) {
			continue
		}
		for _, path := range []string{WorkerSessionFile(dir, rec.TaskID), workerRecordFile(dir, rec.TaskID)} {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func workerRecords(dir string) []WorkerRecord {
	paths, _ := filepath.Glob(workerRecordFile(dir, "task_*"))
	var records []WorkerRecord
	for _, path := range paths {
		name := filepath.Base(path)
		if rec, err := LoadWorkerRecord(dir, name[:len(name)-len(".json")]); err == nil {
			records = append(records, rec)
		}
	}
	return records
}
