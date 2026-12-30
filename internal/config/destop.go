package config

import "slices"

// DestinationOp is one change of one host in [[destinations]]. It is kept as
// what the user did, not as the list that came out of it, so it can be done on
// a list that another process has changed meanwhile.
type DestinationOp struct {
	Dest string
	Kind DestinationOpKind
}

// DestinationOpKind says what a DestinationOp does.
type DestinationOpKind int

const (
	// DestinationAdd adds the host unless it is there.
	DestinationAdd DestinationOpKind = iota
	// DestinationRemove removes the host.
	DestinationRemove
	// DestinationPause and DestinationResume set Paused of a host that is there.
	DestinationPause
	DestinationResume
)

// Apply does the change on c. It never changes the slice c shares with others.
func (op DestinationOp) Apply(c *Config) {
	is := func(d Destination) bool { return d.Dest == op.Dest }
	switch list := slices.Clone(c.Destinations); op.Kind {
	case DestinationAdd:
		if !slices.ContainsFunc(list, is) {
			c.Destinations = append(list, Destination{Dest: op.Dest})
		}
	case DestinationRemove:
		c.Destinations = slices.DeleteFunc(list, is)
	case DestinationPause, DestinationResume:
		for i := range list {
			if is(list[i]) {
				list[i].Paused = op.Kind == DestinationPause
			}
		}
		c.Destinations = list
	}
}
