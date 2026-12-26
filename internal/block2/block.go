package block2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/bits-and-blooms/bloom"
	"github.com/golang/snappy"
	"github.com/tekig/clerk/internal/entity"
	"github.com/tekig/clerk/internal/pb"
	"github.com/tekig/clerk/internal/repository"
	"github.com/tekig/clerk/internal/uuid"
	"github.com/tekig/clerk/internal/writer"
	"github.com/tekig/clerk/internal/x/xtime"
)

type Block struct {
	id           string
	storage      repository.Storage
	blockWriter  *writer.Counter[*writer.Snappy[*writer.Counter[io.WriteCloser]]]
	indexWriter  io.WriteCloser
	currentIndex *pb.Index_Chunk
	prevSize     int
	count        int
	start        time.Time
	end          time.Time

	wmu    sync.Mutex   // mutex from write
	rmu    sync.RWMutex // mutex from read
	imu    sync.Mutex   // mutex from currentIndex, shared by write and read
	closed bool

	// Maximum time that data can be in the buffer.
	// If there are few events, the last event may be displayed as not found.
	maxBufDuration *xtime.Ticker
	maxChunkSize   int
}

type BlockOption func(*Block)

func MaxChunkSize(size int) BlockOption {
	return func(b *Block) {
		b.maxChunkSize = size
	}
}

func NewBlock(s repository.Storage, id string, options ...BlockOption) (*Block, error) {
	wblock, err := s.Write(context.Background(), id, entity.NameData)
	if err != nil {
		return nil, fmt.Errorf("create block: %w", err)
	}

	windex, err := s.Write(context.Background(), id, entity.NameIndex)
	if err != nil {
		return nil, fmt.Errorf("create index: %w", err)
	}

	block := &Block{
		storage: s,
		id:      id,
		blockWriter: writer.NewCounter(
			writer.NewSnappy(
				writer.NewCounter(wblock),
			),
		),
		indexWriter: windex,
		currentIndex: &pb.Index_Chunk{
			Mark: &pb.Index_Chunk_Mark{
				Size:   -1,
				Offset: 0,
			},
		},
		start: time.Now(),
		end:   time.Now(),

		maxBufDuration: xtime.NewTicker(30 * time.Second),
		maxChunkSize:   64 * 1024 * 1024,
	}

	go func() {
		for range block.maxBufDuration.C() {
			if block.wmu.TryLock() {
				if block.closed {
					block.wmu.Unlock()
					break
				}
				_ = block.blockWriter.Origin().Flush()
				block.wmu.Unlock()
			}
		}
	}()

	for _, o := range options {
		o(block)
	}

	return block, nil
}

func (b *Block) Write(event *pb.Event) error {
	b.wmu.Lock()
	defer b.wmu.Unlock()

	if b.closed {
		return fmt.Errorf("block alredy closed")
	}

	if b.blockWriter.Size()-b.prevSize > b.maxChunkSize {
		if err := b.nextChuck(); err != nil {
			return fmt.Errorf("next chuck: %w", err)
		}
	}

	if err := Encode(event, b.blockWriter); err != nil {
		return fmt.Errorf("write event: %w", err)
	}

	b.imu.Lock()
	b.currentIndex.Ids = append(b.currentIndex.Ids, event.Id)
	b.imu.Unlock()
	b.count++

	id, err := uuid.FromBytes(event.Id)
	if err != nil {
		return fmt.Errorf("read uuid from byte: %w", err)
	}

	if b.start.After(id.Time()) {
		b.start = id.Time()
	}
	if b.end.Before(id.Time()) {
		b.end = id.Time()
	}

	return nil
}

func (b *Block) Search(ctx context.Context, target uuid.UUID) (*pb.Event, error) {
	b.rmu.RLock()
	defer b.rmu.RUnlock()

	if b.closed {
		return nil, fmt.Errorf("block already closed")
	}

	mark, err := b.indexSearch(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("index search: %w", err)
	}

	block, err := b.storage.ReadRange(ctx, b.id, entity.NameData, int(mark.Offset), int(mark.Size))
	if err != nil {
		return nil, fmt.Errorf("read range: %w", err)
	}
	defer block.Close()

	snap := snappy.NewReader(block)

	for {
		event := &pb.Event{}
		if err := Decode(event, snap); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("read event: %w", err)
		}
		if uuid.UUID(event.Id) == target {
			return event, nil
		}
	}

	return nil, fmt.Errorf("nothing found in the specified mark")
}

func (b *Block) indexSearch(ctx context.Context, target uuid.UUID) (*pb.Index_Chunk_Mark, error) {
	// Snapshot of the current chunk. Write only appends after len(Ids)
	// and Mark is replaced, not modified, so it can be scanned without holding the mutex.
	b.imu.Lock()
	ids := b.currentIndex.Ids
	mark := b.currentIndex.Mark
	b.imu.Unlock()

	for _, id := range ids {
		if uuid.UUID(id) == target {
			return mark, nil
		}
	}

	idx, err := b.storage.Read(ctx, b.id, entity.NameIndex)
	if err != nil {
		return nil, fmt.Errorf("open index: %w", err)
	}
	defer idx.Close()

	for {
		index := &pb.Index_Chunk{}
		if err := Decode(index, idx); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("read index: %w", err)
		}
		for _, id := range index.Ids {
			if uuid.UUID(id) == target {
				return index.Mark, nil
			}
		}
	}

	return nil, entity.ErrNotFound
}

func (b *Block) ID() string {
	return b.id
}

func (b *Block) WritedSize() int {
	return b.blockWriter.Size()
}

func (b *Block) CompressedSize() int {
	return b.blockWriter.Origin().Origin().Size()
}

func (b *Block) Close() error {
	b.wmu.Lock()
	defer b.wmu.Unlock()

	b.rmu.Lock()
	defer b.rmu.Unlock()

	if b.closed {
		return fmt.Errorf("block already clodes")
	}

	b.closed = true

	b.maxBufDuration.Close()

	// Closing a file removes its local copy, so both files are closed even
	// after an error, otherwise they would fill up the disk
	err := b.flush()
	if closeErr := b.blockWriter.Origin().Origin().Origin().Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("file close: %w", closeErr))
	}

	// A block without data must not get into the search
	if err == nil {
		if bloomErr := b.createBloom(context.Background()); bloomErr != nil {
			err = fmt.Errorf("create bloom: %w", bloomErr)
		}
	}

	if closeErr := b.indexWriter.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("index close: %w", closeErr))
	}

	return err
}

// flush writes the buffered data to the file.
func (b *Block) flush() error {
	if err := b.nextChuck(); err != nil {
		return fmt.Errorf("next chuck: %w", err)
	}

	if err := b.blockWriter.Origin().Close(); err != nil {
		return fmt.Errorf("snappy close: %w", err)
	}

	return nil
}

func (b *Block) createBloom(ctx context.Context) error {
	idx, err := b.storage.Read(ctx, b.id, entity.NameIndex)
	if err != nil {
		return fmt.Errorf("open index: %w", err)
	}
	defer idx.Close()

	bl := bloom.NewWithEstimates(uint(b.count), 0.01)
	for {
		index := &pb.Index_Chunk{}
		if err := Decode(index, idx); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("read index: %w", err)
		}
		for _, id := range index.Ids {
			bl.Add(id)
		}
	}

	buf := bytes.NewBuffer(nil)
	if _, err := bl.WriteTo(buf); err != nil {
		return fmt.Errorf("conv bloom: %w", err)
	}

	bloom, err := b.storage.Write(ctx, b.id, entity.NameBloom)
	if err != nil {
		return fmt.Errorf("create bloom: %w", err)
	}
	if err := Encode(&pb.Filters{
		Bloom: buf.Bytes(),
		TimeMillis: &pb.Filters_TimeMillis{
			Start: b.start.UnixMilli(),
			End:   b.end.UnixMilli(),
		},
	}, bloom); err != nil {
		return fmt.Errorf("write bloom: %w", errors.Join(err, bloom.Close()))
	}

	if err := bloom.Close(); err != nil {
		return fmt.Errorf("close bloom: %w", err)
	}

	return nil
}

func (b *Block) nextChuck() error {
	b.prevSize = b.blockWriter.Size()

	if err := b.blockWriter.Origin().Flush(); err != nil {
		return fmt.Errorf("%w: flush block: %w", ErrWrite, err)
	}

	b.blockWriter.Origin().Mark()

	b.imu.Lock()
	index := b.currentIndex
	// Mark may be held by Search, so it is replaced instead of modified
	index.Mark = &pb.Index_Chunk_Mark{
		Size:   int64(b.blockWriter.Origin().Origin().Size()) - index.Mark.Offset,
		Offset: index.Mark.Offset,
	}

	b.currentIndex = &pb.Index_Chunk{
		Mark: &pb.Index_Chunk_Mark{
			Size:   -1,
			Offset: int64(b.blockWriter.Origin().Origin().Size()),
		},
	}
	b.imu.Unlock()

	if err := Encode(index, b.indexWriter); err != nil {
		return fmt.Errorf("write index: %w", err)
	}

	return nil
}
