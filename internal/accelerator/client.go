package accelerator

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"

	"github.com/capyvara/unity-accelerator-adapters/internal/wire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

const (
	ChunkSize = 60 << 10
	maxFrame  = 1 << 20
)

var ErrSuperseded = errors.New("write superseded")
var ErrDenied = errors.New("write denied")
var ErrMiss = errors.New("cache miss")

type Client struct {
	*pool
	Namespace string
}

func send(w io.Writer, id uint32, msg proto.Message, more bool) error {
	payload, err := anypb.New(msg)
	if err != nil {
		return err
	}
	// Accelerator 1.6 uses a four-byte little-endian frame size excluding itself.
	frame, err := proto.MarshalOptions{}.MarshalAppend(make([]byte, 4), &wire.Segment{
		Id: id, Payload: payload, Continues: more,
	})
	if err != nil {
		return err
	}
	binary.LittleEndian.PutUint32(frame[:4], uint32(len(frame)-4))
	_, err = w.Write(frame)
	return err
}

func receive(r io.Reader, id uint32, msg proto.Message) (bool, error) {
	var size uint32
	if err := binary.Read(r, binary.LittleEndian, &size); err != nil {
		return false, err
	}
	if size == 0 || size > maxFrame {
		return false, fmt.Errorf("invalid frame size %d", size)
	}
	frame := make([]byte, size)
	if _, err := io.ReadFull(r, frame); err != nil {
		return false, err
	}
	var seg wire.Segment
	if err := proto.Unmarshal(frame, &seg); err != nil {
		return false, err
	}
	if seg.Id != id || seg.Payload == nil {
		return false, errors.New("invalid response segment")
	}
	var failure wire.Error
	if seg.Payload.MessageIs(&failure) {
		if err := seg.Payload.UnmarshalTo(&failure); err != nil {
			return false, err
		}
		return false, fmt.Errorf("Accelerator RPC error %d: %s", failure.Code, failure.Details)
	}
	return seg.Continues, seg.Payload.UnmarshalTo(msg)
}

var ErrUpload = errors.New("incomplete upload")

func (a Client) Put(ctx context.Context, key string, size int64, src io.Reader) error {
	if size < 0 {
		return ErrUpload
	}
	return a.exchange(ctx, false, func(s *session) error {
		buf := make([]byte, min(size, ChunkSize))
		for offset := int64(0); ; {
			part := buf[:min(int64(len(buf)), size-offset)]
			if _, err := io.ReadFull(src, part); err != nil {
				return fmt.Errorf("%w: %v", ErrUpload, err)
			}
			crc := crc32.ChecksumIEEE(part)
			var msg proto.Message
			if offset == 0 {
				msg = &wire.PutRequest{Namespace: a.Namespace, Key: key, Size: uint64(size), Value: part, Checksum: crc}
			} else {
				msg = &wire.Chunk{Offset: uint64(offset), Value: part, Checksum: crc}
			}
			offset += int64(len(part))
			if err := send(s, s.id, msg, offset < size); err != nil {
				return err
			}
			if offset == size {
				break
			}
		}
		var ack wire.PutResponse
		more, err := receive(s, s.id, &ack)
		if err != nil {
			return err
		}
		if !more {
			switch ack.Code {
			case wire.PutResponse_SUPERSEDED:
				return ErrSuperseded
			case wire.PutResponse_DENIED:
				return ErrDenied
			}
		}
		if more || ack.Code != wire.PutResponse_OK {
			return fmt.Errorf("invalid PUT acknowledgement: %s, continues=%t", ack.Code, more)
		}
		return nil
	})
}

func checkResult(code wire.GetResponse_Result, more bool) error {
	if code == wire.GetResponse_OK {
		return nil
	}
	if !more && (code == wire.GetResponse_KEY_NOT_FOUND || code == wire.GetResponse_NAMESPACE_NOT_FOUND) {
		return ErrMiss
	}
	return fmt.Errorf("Accelerator read failed: %s", code)
}

func (a Client) Head(ctx context.Context, key string) (uint64, error) {
	var res wire.HeadResponse
	err := a.exchange(ctx, true, func(s *session) error {
		if err := send(s, s.id, &wire.HeadRequest{Namespace: a.Namespace, Key: key}, false); err != nil {
			return err
		}
		more, err := receive(s, s.id, &res)
		if err != nil {
			return err
		}
		if err := checkResult(res.Code, more); err != nil {
			return err
		}
		if more || res.Key != key || res.Namespace != a.Namespace {
			return errors.New("invalid HEAD metadata")
		}
		return nil
	})
	return res.Size, err
}

// begin publishes the total length only after the first chunk has passed
// validation. A late failure must interrupt the HTTP stream, never replay it.
type BeginObject func(size uint64) (io.Writer, error)

func (a Client) Get(ctx context.Context, key string, begin BeginObject) error {
	return a.exchange(ctx, true, func(s *session) error {
		if err := send(s, s.id, &wire.GetRequest{Namespace: a.Namespace, Key: key}, false); err != nil {
			return err
		}
		return readObject(s, s.id, a.Namespace, key, func(size uint64) (io.Writer, error) {
			s.published = true
			return begin(size)
		})
	})
}

func readObject(r io.Reader, id uint32, namespace, key string, begin BeginObject) error {
	var res wire.GetResponse
	more, err := receive(r, id, &res)
	if err != nil {
		return err
	}
	if err := checkResult(res.Code, more); err != nil {
		return err
	}
	if res.Key != key || res.Namespace != namespace {
		return errors.New("invalid GET metadata")
	}
	var dst io.Writer
	var offset uint64
	part, crc := res.Value, res.Checksum
	for {
		n := uint64(len(part))
		if n > res.Size-offset || (more && n == 0) || more != (offset+n < res.Size) || crc32.ChecksumIEEE(part) != crc {
			return errors.New("invalid GET length, continuation or checksum")
		}
		if dst == nil {
			dst, err = begin(res.Size)
			if err != nil {
				return err
			}
		}
		written, err := dst.Write(part)
		if err != nil {
			return err
		}
		if written != len(part) {
			return io.ErrShortWrite
		}
		if !more {
			return nil
		}
		offset += n
		var next wire.Chunk
		more, err = receive(r, id, &next)
		if err != nil {
			return err
		}
		if next.Offset != offset {
			return errors.New("incorrect chunk offset")
		}
		part, crc = next.Value, next.Checksum
	}
}
