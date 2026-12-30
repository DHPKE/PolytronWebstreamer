package main

// tr10Kinds are the streams a channel can send and receive over TR-10, in the
// order the helper gets them. Whatever is done for each goes through this list.
var tr10Kinds = []string{"video", "audio"}

// of gives the settings of one received stream.
func (t *TR10Input) of(kind string) *TR10Receive {
	if kind == "audio" {
		return &t.Audio
	}
	return &t.Video
}

// tr10Sending are the settings of one sent stream.
type tr10Sending struct {
	wanted  bool       // the owner switched it on
	groups  [2]*string // one for each network
	off     *bool      // a controller switched it off
	pathOff *[2]bool
}

func (o *TR10Output) of(kind string) tr10Sending {
	if kind == "audio" {
		return tr10Sending{o.Audio, [2]*string{&o.AudioGroup, &o.AudioGroup2}, &o.AudioOff, &o.AudioPathOff}
	}
	return tr10Sending{o.Video != "", [2]*string{&o.VideoGroup, &o.VideoGroup2}, &o.VideoOff, &o.VideoPathOff}
}

// tr10FirstGroups are the first addresses to give out, one for each network.
var tr10FirstGroups = map[string][2]string{
	"video": {"239.255.40.1", "239.255.41.1"},
	"audio": {"239.255.50.1", "239.255.51.1"},
}

// groups lists the addresses of all streams, set or not.
func (o TR10Output) groups() (list []string) {
	for path := range 2 {
		for _, kind := range tr10Kinds {
			list = append(list, *o.of(kind).groups[path])
		}
	}
	return list
}

func (s tr10Sending) on() bool { return s.wanted && !*s.off }
