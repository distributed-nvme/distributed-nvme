package csi

import (
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The storage class parameters (csi.md, The volume model): the dnv cluster
// the class names, and the shape of the pool every volume of the class
// gets. Any other key is refused, so a typo never passes silently; the keys
// Kubernetes reserves for itself are ignored, since the provisioner strips
// them from a create but hands them over whole with a capacity query.
const (
	paramCluster = "cluster"
	paramLegs    = "legs"
	paramCntlrs  = "cntlrs"

	kubernetesParamPrefix = "csi.storage.k8s.io/"
)

// params is a storage class's settings, parsed and defaulted.
type params struct {
	cluster string
	legs    uint32
	cntlrs  uint32
}

// parseParams reads the parameters of a storage class. The cluster defaults
// to the gateway's default cluster, the legs of each group to
// common.DefaultLegCntPerGrp and the cntlr count to the gateway's default.
func parseParams(m map[string]string) (params, error) {
	p := params{legs: common.DefaultLegCntPerGrp}
	for key, value := range m {
		if strings.HasPrefix(key, kubernetesParamPrefix) {
			continue
		}
		value = strings.TrimSpace(value)
		switch key {
		case paramCluster:
			if err := checkClusterName(value); err != nil {
				return params{}, err
			}
			p.cluster = value
		case paramLegs:
			n, err := strconv.ParseUint(value, 10, 32)
			if err != nil || n < common.MinLegCntPerGrp ||
				n > common.MaxLegCntPerGrp {
				return params{}, status.Errorf(codes.InvalidArgument,
					"parameter %s must be a leg count from %d to %d, got %q",
					paramLegs, common.MinLegCntPerGrp,
					common.MaxLegCntPerGrp, value)
			}
			p.legs = uint32(n)
		case paramCntlrs:
			n, err := strconv.ParseUint(value, 10, 32)
			if err != nil || n < common.MinCntlrCntPerSp ||
				n > common.MaxCntlrCntPerSp {
				return params{}, status.Errorf(codes.InvalidArgument,
					"parameter %s must be a cntlr count from %d to %d, got %q",
					paramCntlrs, common.MinCntlrCntPerSp,
					common.MaxCntlrCntPerSp, value)
			}
			p.cntlrs = uint32(n)
		default:
			return params{}, status.Errorf(codes.InvalidArgument,
				"unknown parameter %q; the parameters are %s, %s and %s",
				key, paramCluster, paramLegs, paramCntlrs)
		}
	}
	return p, nil
}

// redundConf is the redundancy a pool of the class is created with: every
// group a mirror of the class's legs, its region size the cluster's.
func (p params) redundConf() *pb.RedundConf {
	return &pb.RedundConf{
		RedundKind: &pb.RedundConf_RedundMirror{
			RedundMirror: &pb.RedundMirror{LegCnt: p.legs},
		},
	}
}
