package accelerator

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"testing"

	"github.com/capyvara/unity-accelerator-adapters/internal/wire"
)

func TestReadObject(t *testing.T) {
	part := []byte("abc")
	checksum := crc32.ChecksumIEEE(part)
	for _, tt := range []struct {
		name         string
		size, offset uint64
		crc          uint32
		valid        bool
	}{
		{"valid", 6, 3, checksum, true},
		{"corrupt", 6, 3, checksum + 1, false},
		{"gap", 6, 4, checksum, false},
		{"overlap", 6, 2, checksum, false},
		{"truncated", 7, 3, checksum, false},
		{"overflow", 5, 3, checksum, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			buf := new(bytes.Buffer)
			first := &wire.GetResponse{Namespace: "ns", Key: "/key", Size: tt.size, Value: part, Checksum: checksum}
			if err := send(buf, 1, first, true); err != nil {
				t.Fatal(err)
			}
			if err := send(buf, 1, &wire.Chunk{Offset: tt.offset, Value: part, Checksum: tt.crc}, false); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err := readObject(buf, 1, "ns", "/key", func(uint64) (io.Writer, error) { return &out, nil })
			data := out.Bytes()
			if tt.valid {
				if err != nil || string(data) != "abcabc" {
					t.Fatalf("%q %v", data, err)
				}
			} else if err == nil || len(data) > 3 {
				t.Fatalf("accepted %q: %v", data, err)
			}
		})
	}
}

func TestMissCodes(t *testing.T) {
	for _, code := range []wire.GetResponse_Result{wire.GetResponse_NAMESPACE_NOT_FOUND, wire.GetResponse_KEY_NOT_FOUND, wire.GetResponse_DENIED, wire.GetResponse_ERROR} {
		buf := new(bytes.Buffer)
		if err := send(buf, 1, &wire.GetResponse{Code: code}, false); err != nil {
			t.Fatal(err)
		}
		err := readObject(buf, 1, "ns", "key", nil)
		missing := code == wire.GetResponse_NAMESPACE_NOT_FOUND || code == wire.GetResponse_KEY_NOT_FOUND
		if err == nil || errors.Is(err, ErrMiss) != missing {
			t.Errorf("code %v: %v", code, err)
		}
	}
}

func TestInvalidFrame(t *testing.T) {
	for _, n := range []uint32{0, 10, maxFrame + 1} {
		buf := bytes.NewReader(binary.LittleEndian.AppendUint32(nil, n))
		if _, err := receive(buf, 1, new(wire.GetResponse)); err == nil {
			t.Errorf("accepted empty frame announcing %d", n)
		}
	}
	buf := new(bytes.Buffer)
	if err := send(buf, 1, &wire.PutResponse{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := receive(buf, 1, new(wire.GetResponse)); err == nil {
		t.Error("accepted wrong response type")
	}
}
