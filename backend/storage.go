package backend

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/puzpuzpuz/xsync/v3"
)

// localStorageQuota caps one napp's localStorage, like browsers do (~5MB).
// Both the JS shim (which throws synchronously) and the Go side enforce it.
const localStorageQuota = 5 * 1024 * 1024

// LocalStorageQuota is the per-napp localStorage cap in bytes.
func LocalStorageQuota() int { return localStorageQuota }

type nappStorage struct {
	mu   sync.Mutex
	data map[string]string
	size int // sum of len(key)+len(value) in bytes, utf-8
}

var storages = xsync.NewMapOf[string, *nappStorage]()

// storageFileFor maps a napp id to a collision-free storage file. Napp ids
// contain author-controlled d-tags, so appending a SHA-256 digest suffix
// prevents two distinct napp IDs whose sanitized prefixes match (e.g. "a/b"
// vs "a_b") from sharing a localStorage file.
func storageFileFor(nappID string) string {
	sum := sha256.Sum256([]byte(nappID))
	return filepath.Join(dataDir, "storage", safeStoragePrefix(nappID)+"-"+hex.EncodeToString(sum[:8])+".json")
}

func legacyStorageFileFor(nappID string) string {
	return filepath.Join(dataDir, "storage", safeStoragePrefix(nappID)+".json")
}

func safeStoragePrefix(nappID string) string {
	var b strings.Builder
	for _, r := range nappID {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '.' || r == '~' {
			b.WriteRune(r)
		} else {
			b.WriteString("_")
		}
	}
	name := b.String()
	if name == "" || name == "." || name == ".." {
		name = "_"
	}
	name = filepath.Base(name)
	if len(name) > 80 {
		name = name[:80]
	}
	return name
}

// StorageFile is the path of a napp's localStorage file, so platforms that
// read the snapshot themselves (the desktop child process) can find it.
func StorageFile(nappID string) string { return storageFileFor(nappID) }

func storageFor(nappID string) *nappStorage {
	s, _ := storages.LoadOrCompute(nappID, func() *nappStorage { return loadStorage(nappID) })
	return s
}

func loadStorage(nappID string) *nappStorage {
	s := &nappStorage{data: make(map[string]string)}
	// read the JSON file into memory on first access; fall back to the legacy
	// unsuffixed filename once if a pre-migration file exists on disk.
	raw, err := os.ReadFile(storageFileFor(nappID))
	// the legacy fallback runs only when the id itself is already safe: a
	// new napp whose id contains unsafe characters must not be able to read
	// (or, in deleteStorage, delete) a pre-migration napp's file by collision
	if err != nil && os.IsNotExist(err) && safeStoragePrefix(nappID) == nappID {
		raw, err = os.ReadFile(legacyStorageFileFor(nappID))
	}
	if err == nil && len(raw) > 0 {
		var disk map[string]string
		if err := json.Unmarshal(raw, &disk); err == nil {
			for k, v := range disk {
				if s.size+len(k)+len(v) > localStorageQuota {
					break
				}
				s.data[k] = v
				s.size += len(k) + len(v)
			}
		}
	}
	return s
}

// deleteStorage removes a napp's persisted and in-memory localStorage.
func deleteStorage(nappID string) {
	storages.Delete(nappID)
	_ = os.Remove(storageFileFor(nappID))
	if safeStoragePrefix(nappID) == nappID {
		_ = os.Remove(legacyStorageFileFor(nappID))
	}
}

// storageSnapshot returns a copy of a napp's store for injection at
// document-start. The JS shim runs synchronously from this snapshot; writes
// go back through the storageSet/Remove/Clear rpcs.
func storageSnapshot(nappID string) map[string]string {
	s := storageFor(nappID)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.data))
	for k, v := range s.data {
		out[k] = v
	}
	return out
}

// StorageSnapshotJSON is the snapshot as a JSON object string, for WindowSpec.
func StorageSnapshotJSON(nappID string) string {
	raw, err := json.Marshal(storageSnapshot(nappID))
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func storagePersistLocked(nappID string, data map[string]string) {
	dir := filepath.Join(dataDir, "storage")
	if err := os.MkdirAll(dir, 0700); err != nil {
		log.Error().Err(err).Msg("could not create storage dir")
		return
	}
	raw, err := json.Marshal(data)
	if err != nil {
		log.Error().Err(err).Msg("could not marshal napp storage")
		return
	}
	// write to disk on writes, atomically: temp file + rename
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		log.Error().Err(err).Msg("could not write napp storage")
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, storageFileFor(nappID)); err != nil {
		os.Remove(tmpName)
		log.Error().Err(err).Msg("could not persist napp storage")
	}
}

var errQuotaExceeded = errors.New("localStorage quota exceeded (5MB)")

func storageSet(nappID, key, value string) error {
	s := storageFor(nappID)
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.data[key]
	delta := len(key) + len(value)
	if ok {
		delta -= len(key) + len(old)
	}
	if s.size+delta > localStorageQuota {
		return errQuotaExceeded
	}
	s.data[key] = value
	s.size += delta
	storagePersistLocked(nappID, s.data)
	return nil
}

func storageRemove(nappID, key string) bool {
	s := storageFor(nappID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.data[key]; ok {
		delete(s.data, key)
		s.size -= len(key) + len(old)
		storagePersistLocked(nappID, s.data)
		return true
	}
	return false
}

func storageClear(nappID string) bool {
	s := storageFor(nappID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.data) == 0 {
		return false
	}
	s.data = make(map[string]string)
	s.size = 0
	storagePersistLocked(nappID, s.data)
	return true
}

// broadcastStorage tells every other open window of the same napp about a
// mutation, so its shim applies it and fires the storage event browsers
// fire in every document sharing a store except the one that wrote.
// It rides the existing eval transport both shells already run, so no shell
// changes are needed. When the target page hasn't installed the hook yet
// (mid-boot) the snippet falls back to patching its __nappStorage seed,
// which the shim then starts from.
func broadcastStorage(nappID, exceptInstance, op, key, value string) {
	code := storageApplyCode(op, key, value)
	for _, ci := range runningForNapp(nappID) {
		if ci.instance == exceptInstance {
			continue
		}
		if ci.napp.IsWasm() {
			raw, _ := json.Marshal(map[string]string{"op": op, "key": key, "value": value})
			ci.send(WireMsg{T: "storage", Params: string(raw)})
			continue
		}
		ci.eval(code)
	}
}

func storageApplyCode(op, key, value string) string {
	kb, err := json.Marshal(key)
	if err != nil {
		kb = []byte("null")
	}
	vb, err := json.Marshal(value)
	if err != nil {
		vb = []byte("null")
	}
	if op == "clear" {
		kb, vb = []byte("null"), []byte("null")
	}
	return `(function(op,k,v){var f=window.__bridge_storage_apply;` +
		`if(f){try{f(op,k,v)}catch(e){}return;}` +
		`try{var s=window.__nappStorage;` +
		`if(!s||typeof s!=="object")s=window.__nappStorage={};` +
		`if(op==="set")s[k]=v;` +
		`else if(op==="remove")delete s[k];` +
		`else if(op==="clear")window.__nappStorage={};` +
		`}catch(e){}})(` + jsonString(op) + `,` + string(kb) + `,` + string(vb) + `)`
}

func jsonString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(b)
}
