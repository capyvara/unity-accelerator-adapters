package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"unity-accelerator-webdav/internal/wire"
)

const (
	chunkSize = 60 << 10
	maxFrame  = 1 << 20
	maxObject = 64 << 20
)

var errMiss = errors.New("cache miss")

type accelerator struct {
	*pool
	namespace string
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

func (a accelerator) Put(ctx context.Context, key string, data []byte) error {
	return a.exchange(ctx, false, func(conn *session) error {
		end := min(chunkSize, len(data))
		first := &wire.PutRequest{Namespace: a.namespace, Key: key, Size: uint64(len(data)),
			Value: data[:end], Checksum: crc32.ChecksumIEEE(data[:end])}
		if err := send(conn, conn.id, first, end < len(data)); err != nil {
			return err
		}
		for start := end; start < len(data); start += chunkSize {
			end = min(start+chunkSize, len(data))
			part := data[start:end]
			chunk := &wire.Chunk{Offset: uint64(start), Value: part, Checksum: crc32.ChecksumIEEE(part)}
			if err := send(conn, conn.id, chunk, end < len(data)); err != nil {
				return err
			}
		}
		var ack wire.PutResponse
		more, err := receive(conn, conn.id, &ack)
		if err != nil {
			return err
		}
		if more || ack.Code != wire.PutResponse_OK {
			return fmt.Errorf("invalid PUT acknowledgement: %s, continues=%t", ack.Code, more)
		}
		return nil
	})
}

func (a accelerator) Get(ctx context.Context, key string) ([]byte, error) {
	var data []byte
	err := a.exchange(ctx, true, func(conn *session) error {
		if err := send(conn, conn.id, &wire.GetRequest{Namespace: a.namespace, Key: key}, false); err != nil {
			return err
		}
		var err error
		data, err = readObject(conn, conn.id, a.namespace, key)
		return err
	})
	return data, err
}

func readObject(r io.Reader, id uint32, namespace, key string) ([]byte, error) {
	var res wire.GetResponse
	more, err := receive(r, id, &res)
	if err != nil {
		return nil, err
	}
	switch res.Code {
	case wire.GetResponse_KEY_NOT_FOUND, wire.GetResponse_NAMESPACE_NOT_FOUND:
		return nil, errMiss
	case wire.GetResponse_OK:
	default:
		return nil, fmt.Errorf("GET failed: %s", res.Code)
	}
	if res.Key != key || res.Namespace != namespace || res.Size > maxObject {
		return nil, errors.New("invalid GET metadata")
	}
	data := make([]byte, 0, int(res.Size))
	part, checksum := res.Value, res.Checksum
	for {
		if len(part) > cap(data)-len(data) || crc32.ChecksumIEEE(part) != checksum {
			return nil, errors.New("invalid GET length or checksum")
		}
		data = append(data, part...)
		if !more {
			break
		}
		if len(part) == 0 || len(data) == cap(data) {
			return nil, errors.New("unexpected continuation")
		}
		var chunk wire.Chunk
		more, err = receive(r, id, &chunk)
		if err != nil {
			return nil, err
		}
		if chunk.Offset != uint64(len(data)) {
			return nil, errors.New("incorrect chunk offset")
		}
		part, checksum = chunk.Value, chunk.Checksum
	}
	if uint64(len(data)) != res.Size {
		return nil, io.ErrUnexpectedEOF
	}
	return data, nil
}
