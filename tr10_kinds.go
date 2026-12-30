package main

// tr10Kinds are the streams a channel can send and receive over TR-10, in the
// order the helper gets them. Whatever is done for each goes through this list.
var tr10Kinds = []string{"video", "audio", "data"}

// tr10Main are those every channel has. Only they belong to the channel's
// input; ancillary data is received by the sender that passes it on, so
// nothing about it can disturb the other outputs.
var tr10Main = tr10Kinds[:2]

// of gives the settings of one received stream.
func (t *TR10Input) of(kind string) *TR10Receive {
	switch kind {
	case "audio":
		return &t.Audio
	case "data":
		return &t.Data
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
	switch kind {
	case "audio":
		return tr10Sending{o.Audio, [2]*string{&o.AudioGroup, &o.AudioGroup2}, &o.AudioOff, &o.AudioPathOff}
	case "data":
		return tr10Sending{o.passesData(), [2]*string{&o.DataGroup, &o.DataGroup2}, &o.DataOff, &o.DataPathOff}
	}
	return tr10Sending{o.Video != "", [2]*string{&o.VideoGroup, &o.VideoGroup2}, &o.VideoOff, &o.VideoPathOff}
}

// passesData tells whether the channel passes ancillary data on, from its TR-10
// input to its TR-10 output. Everything about such data depends on this alone:
// without it nothing is received either, and controllers see nothing of it.
func (o TR10Output) passesData() bool { return o.Data && o.any() }

// kinds are the streams a channel has, and those it could have when they are switched on.
func (o TR10Output) kinds() []string {
	if o.passesData() {
		return tr10Kinds
	}
	return tr10Main
}

// tr10FirstGroups are the first addresses to give out, one for each network.
var tr10FirstGroups = map[string][2]string{
	"video": {"239.255.40.1", "239.255.41.1"},
	"audio": {"239.255.50.1", "239.255.51.1"},
	"data":  {"239.255.60.1", "239.255.61.1"},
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
