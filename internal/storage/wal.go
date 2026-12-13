package storage

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	walCompactThreshold = 200
	maxEventsRetained   = 250
)

// CatalogState holds the full metadata index for buckets, objects, chunks, shares, and events.
type CatalogState struct {
	Buckets map[string]*Bucket                `json:"buckets"`
	Objects map[string]map[string]*ObjectMeta `json:"objects"`
	Chunks  map[string]*ChunkMeta             `json:"chunks"`
	Shares  map[string]*ShareLink             `json:"shares"`
	Events  []ActivityEvent                   `json:"events"`
}

func newCatalogState() *CatalogState {
	return &CatalogState{
		Buckets: make(map[string]*Bucket),
		Objects: make(map[string]map[string]*ObjectMeta),
		Chunks:  make(map[string]*ChunkMeta),
		Shares:  make(map[string]*ShareLink),
		Events:  make([]ActivityEvent, 0, 64),
	}
}

type walEntry struct {
	Op      string         `json:"op"`
	Bucket  *Bucket        `json:"bucket,omitempty"`
	DelBkt  string         `json:"del_bkt,omitempty"`
	Object  *ObjectMeta    `json:"object,omitempty"`
	DelObj  *walObjKey     `json:"del_obj,omitempty"`
	Chunk   *ChunkMeta     `json:"chunk,omitempty"`
	DelChk  string         `json:"del_chk,omitempty"`
	Share   *ShareLink     `json:"share,omitempty"`
	DelShr  string         `json:"del_shr,omitempty"`
	Event   *ActivityEvent `json:"event,omitempty"`
	At      time.Time      `json:"at"`
}

type walObjKey struct {
	Bucket string `json:"bucket"`
	Key    string `json:"key"`
}

// CatalogStore provides crash-safe WAL + atomic snapshot persistence for pool metadata.
type CatalogStore struct {
	metaDir      string
	snapshotPath string
	walPath      string
	walFile      *os.File
	opsSinceSnap int
	state        *CatalogState
}

func openCatalogStore(metaDir string) (*CatalogStore, error) {
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		return nil, err
	}
	cs := &CatalogStore{
		metaDir:      metaDir,
		snapshotPath: filepath.Join(metaDir, "catalog.snapshot.json"),
		walPath:      filepath.Join(metaDir, "catalog.wal"),
		state:        newCatalogState(),
	}

	// 1. Load snapshot if it exists.
	if data, err := os.ReadFile(cs.snapshotPath); err == nil && len(data) > 0 {
		if err := json.Unmarshal(data, cs.state); err != nil {
			return nil, fmt.Errorf("storage: corrupt catalog snapshot: %w", err)
		}
		if cs.state.Buckets == nil {
			cs.state.Buckets = make(map[string]*Bucket)
		}
		if cs.state.Objects == nil {
			cs.state.Objects = make(map[string]map[string]*ObjectMeta)
		}
		if cs.state.Chunks == nil {
			cs.state.Chunks = make(map[string]*ChunkMeta)
		}
		if cs.state.Shares == nil {
			cs.state.Shares = make(map[string]*ShareLink)
		}
	}

	// 2. Replay WAL if it exists.
	if f, err := os.Open(cs.walPath); err == nil {
		scanner := bufio.NewScanner(f)
		// Allow large object manifests up to 16 MB per WAL line.
		scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}
			var e walEntry
			if err := json.Unmarshal(line, &e); err != nil {
				// Ignore truncated tail line from an abrupt power loss.
				continue
			}
			cs.applyEntry(&e)
			cs.opsSinceSnap++
		}
		_ = f.Close()
	}

	// 3. Open WAL for appending.
	wf, err := os.OpenFile(cs.walPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	cs.walFile = wf
	return cs, nil
}

func (cs *CatalogStore) applyEntry(e *walEntry) {
	switch e.Op {
	case "put_bucket":
		if e.Bucket != nil {
			cs.state.Buckets[e.Bucket.Name] = e.Bucket
			if cs.state.Objects[e.Bucket.Name] == nil {
				cs.state.Objects[e.Bucket.Name] = make(map[string]*ObjectMeta)
			}
		}
	case "del_bucket":
		delete(cs.state.Buckets, e.DelBkt)
		delete(cs.state.Objects, e.DelBkt)
	case "put_object":
		if e.Object != nil {
			if cs.state.Objects[e.Object.Bucket] == nil {
				cs.state.Objects[e.Object.Bucket] = make(map[string]*ObjectMeta)
			}
			cs.state.Objects[e.Object.Bucket][e.Object.Key] = e.Object
		}
	case "del_object":
		if e.DelObj != nil && cs.state.Objects[e.DelObj.Bucket] != nil {
			delete(cs.state.Objects[e.DelObj.Bucket], e.DelObj.Key)
		}
	case "put_chunk":
		if e.Chunk != nil {
			cs.state.Chunks[e.Chunk.ID] = e.Chunk
		}
	case "del_chunk":
		delete(cs.state.Chunks, e.DelChk)
	case "put_share":
		if e.Share != nil {
			cs.state.Shares[e.Share.Token] = e.Share
		}
	case "del_share":
		delete(cs.state.Shares, e.DelShr)
	case "event":
		if e.Event != nil {
			cs.state.Events = append(cs.state.Events, *e.Event)
			if len(cs.state.Events) > maxEventsRetained {
				cs.state.Events = cs.state.Events[len(cs.state.Events)-maxEventsRetained:]
			}
		}
	}
}

func (cs *CatalogStore) appendWAL(e walEntry) error {
	e.At = time.Now().UTC()
	cs.applyEntry(&e)

	data, err := json.Marshal(&e)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if _, err := cs.walFile.Write(data); err != nil {
		return err
	}
	if err := cs.walFile.Sync(); err != nil {
		return err
	}
	cs.opsSinceSnap++
	if cs.opsSinceSnap >= walCompactThreshold {
		return cs.Compact()
	}
	return nil
}

// Compact writes an atomic snapshot of the current catalog and truncates the WAL.
func (cs *CatalogStore) Compact() error {
	data, err := json.MarshalIndent(cs.state, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := cs.snapshotPath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, cs.snapshotPath); err != nil {
		return err
	}
	if cs.walFile != nil {
		_ = cs.walFile.Close()
	}
	wf, err := os.OpenFile(cs.walPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	cs.walFile = wf
	cs.opsSinceSnap = 0
	return nil
}

func (cs *CatalogStore) Close() error {
	if cs.walFile == nil {
		return nil
	}
	_ = cs.Compact()
	return cs.walFile.Close()
}
