package validator

import (
	"fmt"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func validateCrossStackIdentities(stacks []config.StackConfig) error {
	seenNames := make(map[string]string, len(stacks))
	seenUIDs := make(map[uint32]string, len(stacks))
	seenGIDs := make(map[uint32]string, len(stacks))

	for i := range stacks {
		st := &stacks[i]
		if prev, dup := seenNames[st.User.Name]; dup {
			return fmt.Errorf("duplicate user name %q configured in stacks %q and %q", st.User.Name, prev, st.Name)
		}
		seenNames[st.User.Name] = st.Name

		if prev, dup := seenUIDs[st.User.UID]; dup {
			return fmt.Errorf("duplicate user uid %d configured in stacks %q and %q", st.User.UID, prev, st.Name)
		}
		seenUIDs[st.User.UID] = st.Name

		if prev, dup := seenGIDs[st.User.GID]; dup {
			return fmt.Errorf("duplicate user gid %d configured in stacks %q and %q", st.User.GID, prev, st.Name)
		}
		seenGIDs[st.User.GID] = st.Name
	}
	return nil
}
