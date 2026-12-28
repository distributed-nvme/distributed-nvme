package cnagent

import (
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The levels of a pool (SpLevel; cnagent.md CN19) are a ladder of layers: each
// level down keeps fewer of a cntlr's layers, top first, and what a level does
// not keep goes through the sweep (sweep.go), at once for what a syncup
// dropped. The lab's ladder case checks it (dataplane/lab/dnvlab/flows_m5.py
// ladder_expect); the mode of an attached gate at each level is gates.go's
// gateModeOf.

// layersOf is the layers a cntlr holds by its role and its pool's level:
// READWRITE, READONLY and NO_CLONE every layer, the hydrators at READWRITE and
// READONLY alone; NO_STORE the subsystem, the namespaces, the legs and the
// mirrors; NO_MIRROR and NO_MIGRATION the subsystem, the namespaces and the
// legs; NO_SIDE the subsystem and the namespaces; DISABLE nothing. A standby
// holds the subsystem and the namespaces of its level alone.
func layersOf(primary bool, level pb.SpLevel) layerSet {
	all := layerSubsystem | layerNamespaces | layerLegs | layerMirrors |
		layerConcats | layerStores | layerBases | layerOptimized
	var l layerSet
	switch level {
	case pb.SpLevel_SP_LEVEL_READWRITE, pb.SpLevel_SP_LEVEL_READONLY:
		l = all | layerHydrate
	case pb.SpLevel_SP_LEVEL_NO_CLONE:
		l = all
	case pb.SpLevel_SP_LEVEL_NO_STORE:
		l = layerSubsystem | layerNamespaces | layerLegs | layerMirrors
	case pb.SpLevel_SP_LEVEL_NO_MIRROR, pb.SpLevel_SP_LEVEL_NO_MIGRATION:
		l = layerSubsystem | layerNamespaces | layerLegs
	case pb.SpLevel_SP_LEVEL_NO_SIDE:
		l = layerSubsystem | layerNamespaces
	}
	if !primary {
		l &= layerSubsystem | layerNamespaces
	}
	return l
}
