package paths

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// RenameWithRetry renomme src vers dst avec plusieurs tentatives (anti-verrouillage Windows).
func RenameWithRetry(src, dst string) error {
	var renameErr error
	for attempt := 0; attempt < 5; attempt++ {
		if err := os.Rename(src, dst); err == nil {
			return nil
		} else {
			renameErr = err
		}
		if attempt < 4 {
			time.Sleep(time.Duration(40*(attempt+1)) * time.Millisecond)
		}
	}
	return renameErr
}

// WriteFileAtomic écrit data dans filePath de manière atomique (fichier temporaire unique + Sync + RenameWithRetry).
func WriteFileAtomic(filePath string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(filePath), 0700); err != nil {
		return err
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	tmpFile := fmt.Sprintf("%s.tmp.%d.%d.%s", filePath, os.Getpid(), time.Now().UnixNano(), hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmpFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpFile)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpFile)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpFile)
		return err
	}
	if err := RenameWithRetry(tmpFile, filePath); err != nil {
		_ = os.Remove(tmpFile)
		return err
	}
	return nil
}
