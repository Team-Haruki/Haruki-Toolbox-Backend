package upload

import (
	"context"
	"errors"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/msgpackcodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/nuverserestore"
)

// The decode limits leave a wide margin over real documents, so one upload may
// still take hundreds of MiB and several of them run side by side. A document
// over a quarter of a limit, which is about twice the largest real one, has to
// get one of a few slots first and keeps it until its data is stored. Ordinary
// uploads never wait here.
const (
	largeDocumentSlots = 2
	largeDocumentShare = 4
)

var largeDocuments = make(chan struct{}, largeDocumentSlots)

func isLargeDocument(size msgpackcodec.Size, limits msgpackcodec.Limits) bool {
	return size.Maps > limits.MaxMaps/largeDocumentShare || size.Values > limits.MaxValues/largeDocumentShare
}

func admitDocument(ctx context.Context, size msgpackcodec.Size, limits msgpackcodec.Limits) (release func(), err error) {
	if !isLargeDocument(size, limits) {
		return func() {}, nil
	}
	select {
	case largeDocuments <- struct{}{}:
		return func() { <-largeDocuments }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// DocumentTooLarge reports an upload refused for what it would take in memory,
// as opposed to one that cannot be read.
func DocumentTooLarge(err error) bool {
	_, decoding := errors.AsType[*msgpackcodec.LimitError](err)
	_, restoring := errors.AsType[*nuverserestore.RowLimitError](err)
	_, storing := errors.AsType[*gamedata.ColumnLimitError](err)
	return decoding || restoring || storing
}
