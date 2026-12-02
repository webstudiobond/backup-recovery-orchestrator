package archive

import (
	"fmt"
	"math"
	"strings"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

// OwnerRemap maps archived numeric stack ownership onto target-host stack IDs during extraction.
type OwnerRemap struct {
	fromUID  int
	fromGID  int
	toUID    int
	toGID    int
	remapUID bool
	remapGID bool
}

// NewOwnerRemap constructs an OwnerRemap converting non-zero source IDs into distinct target IDs.
func NewOwnerRemap(from, to config.UserConfig) OwnerRemap {
	var remap OwnerRemap
	if from.UID > 0 && to.UID > 0 && from.UID != to.UID &&
		uint64(from.UID) <= uint64(math.MaxInt) && uint64(to.UID) <= uint64(math.MaxInt) {
		remap.fromUID = int(from.UID)
		remap.toUID = int(to.UID)
		remap.remapUID = true
	}
	if from.GID > 0 && to.GID > 0 && from.GID != to.GID &&
		uint64(from.GID) <= uint64(math.MaxInt) && uint64(to.GID) <= uint64(math.MaxInt) {
		remap.fromGID = int(from.GID)
		remap.toGID = int(to.GID)
		remap.remapGID = true
	}
	return remap
}

// Active reports whether UID or GID remapping is enabled.
func (r OwnerRemap) Active() bool {
	return r.remapUID || r.remapGID
}

// Apply translates archived uid and gid values when they match the configured source stack IDs.
func (r OwnerRemap) Apply(uid, gid int) (outUID, outGID int) {
	outUID = uid
	outGID = gid
	if r.remapUID && uid == r.fromUID {
		outUID = r.toUID
	}
	if r.remapGID && gid == r.fromGID {
		outGID = r.toGID
	}
	return outUID, outGID
}

// String formats only active UID/GID remapping transitions for diagnostics.
func (r OwnerRemap) String() string {
	var parts []string
	if r.remapUID {
		parts = append(parts, fmt.Sprintf("uid %d->%d", r.fromUID, r.toUID))
	}
	if r.remapGID {
		parts = append(parts, fmt.Sprintf("gid %d->%d", r.fromGID, r.toGID))
	}
	return strings.Join(parts, ", ")
}
