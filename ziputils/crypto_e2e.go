package ziputils

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/WilliamBossard/Gens-Horizon/paths"
)

const (
	e2eMagicV1       = "GHE2E1\x00"
	e2eMagicV2       = "GHE2E2\x00"
	e2eSaltLen       = 16
	e2eNonceLen      = 12
	e2eChunkSize     = 64 * 1024
	e2ePbkdf2ItersV1 = 100000
	e2ePbkdf2ItersV2 = 600000
)

var (
	ErrE2EMismatch = errors.New("E2E_KEY_MISMATCH")
	ErrE2EInvalid  = errors.New("E2E_INVALID_FORMAT")
)

// IsE2EEncryptedFile vérifie si le fichier commence par l'en-tête magique GHE2E1 ou GHE2E2.
func IsE2EEncryptedFile(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	hdr := make([]byte, len(e2eMagicV2))
	n, err := io.ReadFull(f, hdr)
	if err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return false, nil
		}
		return false, err
	}
	s := string(hdr[:n])
	return n == len(e2eMagicV2) && (s == e2eMagicV1 || s == e2eMagicV2), nil
}

func deriveE2EKey(passphrase string, salt []byte, iters int) ([]byte, error) {
	return pbkdf2.Key(sha256.New, passphrase, salt, iters, 32)
}

func makeChunkNonce(baseNonce []byte, chunkIdx uint64, isLast bool) []byte {
	nonce := make([]byte, e2eNonceLen)
	return fillChunkNonce(nonce, baseNonce, chunkIdx, isLast)
}

func fillChunkNonce(dst []byte, baseNonce []byte, chunkIdx uint64, isLast bool) []byte {
	copy(dst, baseNonce)
	var idxBytes [8]byte
	binary.BigEndian.PutUint64(idxBytes[:], chunkIdx)
	for i := 0; i < 8; i++ {
		dst[4+i] ^= idxBytes[i]
	}
	if isLast {
		dst[0] ^= 0x80
	}
	return dst
}

// EncryptFileE2E chiffre srcPath vers dstPath en streaming par blocs AES-256-GCM.
func EncryptFileE2E(srcPath, dstPath, passphrase string) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	return EncryptStreamE2E(in, dstPath, passphrase)
}

// EncryptStreamE2E chiffre le flux in vers dstPath en streaming par blocs AES-256-GCM.
func EncryptStreamE2E(in io.Reader, dstPath, passphrase string) error {
	_, _, err := EncryptStreamE2EWithHash(in, dstPath, passphrase)
	return err
}

type e2eCountWriter struct {
	n int64
}

func (w *e2eCountWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	return len(p), nil
}

// EncryptStreamE2EWithHash chiffre le flux in vers dstPath et retourne le SHA-256 hex et la taille du fichier chiffré.
func EncryptStreamE2EWithHash(in io.Reader, dstPath, passphrase string) (string, int64, error) {
	if passphrase == "" {
		return "", 0, errors.New("passphrase E2E vide")
	}
	salt := make([]byte, e2eSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", 0, err
	}
	baseNonce := make([]byte, e2eNonceLen)
	if _, err := rand.Read(baseNonce); err != nil {
		return "", 0, err
	}
	key, err := deriveE2EKey(passphrase, salt, e2ePbkdf2ItersV2)
	if err != nil {
		return "", 0, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", 0, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", 0, err
	}

	br := bufio.NewReaderSize(in, 256*1024)

	tmpPath := fmt.Sprintf("%s.tmp.%d.%d", dstPath, os.Getpid(), time.Now().UnixNano())
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return "", 0, err
	}
	hasher := sha256.New()
	var cw e2eCountWriter
	bw := bufio.NewWriterSize(io.MultiWriter(out, hasher, &cw), 256*1024)
	committed := false
	defer func() {
		if !committed {
			_ = out.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := bw.Write([]byte(e2eMagicV2)); err != nil {
		return "", 0, err
	}
	if _, err := bw.Write(salt); err != nil {
		return "", 0, err
	}
	if _, err := bw.Write(baseNonce); err != nil {
		return "", 0, err
	}

	buf := make([]byte, e2eChunkSize)
	ctBuf := make([]byte, 0, e2eChunkSize+gcm.Overhead())
	var chunkIdx uint64
	var aad [9]byte
	var nonceBuf [e2eNonceLen]byte
	for {
		n, rErr := io.ReadFull(br, buf)
		isLast := rErr == io.EOF || rErr == io.ErrUnexpectedEOF
		if rErr != nil && !isLast {
			return "", 0, rErr
		}
		if n == 0 && chunkIdx > 0 && isLast {
			// Marqueur de fin explicite si le fichier est un multiple exact de e2eChunkSize
			binary.BigEndian.PutUint64(aad[:8], chunkIdx)
			aad[8] = 1
			ct := gcm.Seal(ctBuf[:0], fillChunkNonce(nonceBuf[:], baseNonce, chunkIdx, true), nil, aad[:])
			var lenBuf [4]byte
			binary.BigEndian.PutUint32(lenBuf[:], uint32(len(ct)))
			if _, err := bw.Write(lenBuf[:]); err != nil {
				return "", 0, err
			}
			if _, err := bw.Write(ct); err != nil {
				return "", 0, err
			}
			break
		}

		binary.BigEndian.PutUint64(aad[:8], chunkIdx)
		if isLast {
			aad[8] = 1
		} else {
			aad[8] = 0
		}
		ct := gcm.Seal(ctBuf[:0], fillChunkNonce(nonceBuf[:], baseNonce, chunkIdx, isLast), buf[:n], aad[:])
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(ct)))
		if _, err := bw.Write(lenBuf[:]); err != nil {
			return "", 0, err
		}
		if _, err := bw.Write(ct); err != nil {
			return "", 0, err
		}
		chunkIdx++
		if isLast {
			break
		}
	}

	if err := bw.Flush(); err != nil {
		return "", 0, err
	}
	if err := out.Sync(); err != nil {
		return "", 0, err
	}
	if err := out.Close(); err != nil {
		return "", 0, err
	}
	if err := paths.RenameWithRetry(tmpPath, dstPath); err != nil {
		return "", 0, err
	}
	committed = true
	return hex.EncodeToString(hasher.Sum(nil)), cw.n, nil
}

// DecryptFileE2E déchiffre srcPath (format GHE2E1/GHE2E2) vers dstPath en vérifiant l'authenticité de chaque bloc.
func DecryptFileE2E(srcPath, dstPath, passphrase string) error {
	return DecryptFileE2EContext(context.Background(), srcPath, dstPath, passphrase)
}

// DecryptFileE2EContext déchiffre srcPath vers dstPath en respectant l'annulation du contexte.
func DecryptFileE2EContext(ctx context.Context, srcPath, dstPath, passphrase string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if passphrase == "" {
		return ErrE2EMismatch
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	br := bufio.NewReaderSize(in, 256*1024)

	hdr := make([]byte, len(e2eMagicV2)+e2eSaltLen+e2eNonceLen)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return fmt.Errorf("%w: en-tête tronqué", ErrE2EInvalid)
	}
	magicStr := string(hdr[:len(e2eMagicV2)])
	var pbkdf2Iters int
	switch magicStr {
	case e2eMagicV2:
		pbkdf2Iters = e2ePbkdf2ItersV2
	case e2eMagicV1:
		pbkdf2Iters = e2ePbkdf2ItersV1
	default:
		return ErrE2EInvalid
	}
	salt := hdr[len(e2eMagicV2) : len(e2eMagicV2)+e2eSaltLen]
	baseNonce := hdr[len(e2eMagicV2)+e2eSaltLen:]

	key, err := deriveE2EKey(passphrase, salt, pbkdf2Iters)
	if err != nil {
		return err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}

	tmpPath := fmt.Sprintf("%s.tmp.%d.%d", dstPath, os.Getpid(), time.Now().UnixNano())
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(out, 256*1024)
	committed := false
	defer func() {
		if !committed {
			_ = out.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	var lenBuf [4]byte
	var chunkIdx uint64
	var aad [9]byte
	var nonceBuf [e2eNonceLen]byte
	maxCt := uint32(e2eChunkSize + gcm.Overhead())
	ctBuf := make([]byte, maxCt)
	ptBuf := make([]byte, 0, e2eChunkSize)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := io.ReadFull(br, lenBuf[:]); err != nil {
			return fmt.Errorf("%w: flux tronqué avant la fin", ErrE2EInvalid)
		}
		ctLen := binary.BigEndian.Uint32(lenBuf[:])
		if ctLen == 0 || ctLen > maxCt {
			return fmt.Errorf("%w: taille de bloc invalide (%d)", ErrE2EInvalid, ctLen)
		}
		ct := ctBuf[:ctLen]
		if _, err := io.ReadFull(br, ct); err != nil {
			return fmt.Errorf("%w: bloc tronqué", ErrE2EInvalid)
		}

		// Essayer d'abord bloc intermédiaire, puis bloc final
		binary.BigEndian.PutUint64(aad[:8], chunkIdx)
		aad[8] = 0
		if pt, err := gcm.Open(ptBuf[:0], fillChunkNonce(nonceBuf[:], baseNonce, chunkIdx, false), ct, aad[:]); err == nil {
			if len(pt) > 0 {
				if _, wErr := bw.Write(pt); wErr != nil {
					return wErr
				}
			}
			chunkIdx++
			continue
		}

		aad[8] = 1
		pt, err := gcm.Open(ptBuf[:0], fillChunkNonce(nonceBuf[:], baseNonce, chunkIdx, true), ct, aad[:])
		if err != nil {
			if chunkIdx == 0 {
				return ErrE2EMismatch
			}
			return fmt.Errorf("%w: bloc %d corrompu ou authentification échouée", ErrE2EInvalid, chunkIdx)
		}
		if len(pt) > 0 {
			if _, wErr := bw.Write(pt); wErr != nil {
				return wErr
			}
		}
		// Vérifier qu'aucun octet non authentifié ne traîne après le bloc final
		var trailing [1]byte
		if n, tErr := io.ReadFull(br, trailing[:]); n > 0 || (tErr != nil && !errors.Is(tErr, io.EOF)) {
			return fmt.Errorf("%w: données non authentifiées en fin de flux E2E", ErrE2EInvalid)
		}
		break
	}

	if err := bw.Flush(); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := paths.RenameWithRetry(tmpPath, dstPath); err != nil {
		return err
	}
	committed = true
	return nil
}
