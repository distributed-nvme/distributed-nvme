//go:build !dnvtest

package dnagent

import (
	"context"

	"github.com/distributed-nvme/distributed-nvme/pb"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// The product build has no test hook (DN48): the converge reads no wrap file,
// makes no error or delay bdev and exports every side as it is
// (testhooks.go holds the hooks of the dnvtest build).

// testHooks is empty in the product build.
type testHooks struct{}

// readTestHooks reads nothing in the product build.
func (s *DnAgentServer) readTestHooks(context.Context) {}

// storeBaseOf is base itself in the product build.
func (s *DnAgentServer) storeBaseOf(
	_ context.Context,
	_ dnIds,
	_ *listing,
	base string,
	_ bool,
) (string, string) {
	return base, ""
}

// wrapSide exports the side as it is in the product build.
func (s *DnAgentServer) wrapSide(
	_ context.Context,
	d dnIds,
	_ *listing,
	req *pb.SyncupSideRequest,
	_ *tgt.Lvol,
	_ bool,
) (string, error) {
	spId, _, sideId := sideIds(req)
	return d.sideAlias(spId, sideId), nil
}

// unwrapSide has nothing to delete in the product build.
func (s *DnAgentServer) unwrapSide(
	context.Context, dnIds, *listing, uint64, uint64,
) error {
	return nil
}

// storeBaseAccepted takes the disk node's store base alone in the product
// build.
func storeBaseAccepted(d dnIds, base string) bool {
	return base == d.storeBase()
}

// wrapBaseOf knows no wrapper in the product build.
func wrapBaseOf(dnIds, string) (string, bool) {
	return "", false
}
