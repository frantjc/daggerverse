package shim

import (
	"github.com/moby/sys/user"
)

// Credential is who a process runs as.
type Credential struct {
	UID    uint32
	GID    uint32
	Groups []uint32
	Home   string
}

// LookupCredential resolves a user as Docker's USER and --user take it, e.g.
// "nobody", "1000", "1000:1000" or "app:app", against the container's
// /etc/passwd and /etc/group, plus any additional groups from --group-add.
func LookupCredential(spec string, groupAdd []string) (*Credential, error) {
	execUser, err := user.GetExecUserPath(spec, &user.ExecUser{Home: "/"}, "/etc/passwd", "/etc/group")
	if err != nil {
		return nil, err
	}
	gids := execUser.Sgids
	if len(groupAdd) > 0 {
		added, err := user.GetAdditionalGroupsPath(groupAdd, "/etc/group")
		if err != nil {
			return nil, err
		}
		gids = append(gids, added...)
	}

	cred := &Credential{UID: uint32(execUser.Uid), GID: uint32(execUser.Gid), Home: execUser.Home}
	for _, gid := range gids {
		cred.Groups = append(cred.Groups, uint32(gid))
	}
	return cred, nil
}
