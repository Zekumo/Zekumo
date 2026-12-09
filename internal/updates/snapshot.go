package updates

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
)

var (
	errSnapshotSize   = errors.New("stored size differs from its declaration")
	errSnapshotDigest = errors.New("stored SHA-256 differs from its declaration")
)

type cancelReader struct {
	ctx context.Context
	io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func verifySnapshot(ctx context.Context, r io.Reader, size int64, want string) error {
	if size < 0 {
		return errSnapshotSize
	}
	h := sha256.New()
	reader := cancelReader{ctx, r}
	if _, err := io.CopyN(h, reader, size); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return errSnapshotSize
		}
		return err
	}
	// 检查第 size+1 个字节，不依赖 size+1 的整数运算，也不会读取整份超长对象。
	var extra [1]byte
	n, err := io.ReadFull(reader, extra[:])
	if n != 0 {
		return errSnapshotSize
	}
	if !errors.Is(err, io.EOF) {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return errSnapshotDigest
	}
	return nil
}
