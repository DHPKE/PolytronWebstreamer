package main

// The NMOS control protocol (IS-12): commands, subscriptions and notifications
// as JSON over a WebSocket. It reads and changes the device model
// (nmos_model.go); the monitors in it follow the senders and receivers.
//
// The control outlives a node that starts anew with other settings. Its lock
// comes after the node's, and nothing is written to the network under it.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	nmosControl   = "/x-nmos/ncp/v1.0"
	controlMost   = 32      // clients at the same time
	controlAnswer = 1 << 20 // bytes, the largest answer to one message
)

type control struct {
	file string        // empty: nothing is kept
	wake chan struct{} // something is to be kept
	open atomic.Int32  // connections

	mu      sync.Mutex
	serial  string // of the device: the ID of the node
	objects map[int]*ncObject
	order   []int // members of the root block
	next    int
	kept    map[string]*ncKept // by path
	clients map[*ncClient]bool
}

type ncClient struct {
	ws     *webSocket
	who    string
	rights *ncRights // nil: everything is allowed
	wants  map[int]bool
	pile   []obj // notifications of the change that is made now
}

// ncRights are the paths of the objects a token is good for.
type ncRights struct {
	read, write []string
	until       time.Time
}

func (r *ncRights) may(write bool, path string) bool {
	if r == nil {
		return true
	}
	list := r.read
	if write {
		list = r.write
	}
	// "root.*" is meant to include the root itself.
	return slices.ContainsFunc(list, func(x string) bool { return glob(x, path) || glob(x, path+".") })
}

func newControl(file string) *control {
	c := &control{file: file, wake: make(chan struct{}, 1), objects: map[int]*ncObject{}, kept: map[string]*ncKept{}, clients: map[*ncClient]bool{}}
	if file != "" {
		if b, err := os.ReadFile(file); err == nil {
			if json.Unmarshal(b, &c.kept) != nil || c.kept == nil {
				log.Printf("NMOS: %s is damaged, the labels of the controllers are gone", file)
				c.kept = map[string]*ncKept{}
			}
			maps.DeleteFunc(c.kept, func(_ string, k *ncKept) bool { return k == nil })
		}
	}
	c.add("root", ncBlock, "Polytron Webstreamer")
	c.add("DeviceManager", ncDeviceManager, "What this device is")
	c.add("ClassManager", ncClassManager, "The classes and data types of this device")
	return c
}

func (c *control) add(role string, class []int, description string) *ncObject {
	c.next++
	o := &ncObject{oid: c.next, role: role, class: class, description: description}
	if o.kept = c.kept[o.path()]; o.kept == nil {
		o.kept = &ncKept{}
		c.kept[o.path()] = o.kept
	}
	c.objects[o.oid] = o
	if o.oid != ncRoot {
		c.order = append(c.order, o.oid)
	}
	return o
}

func (c *control) members() (list []*ncObject) {
	for _, oid := range c.order {
		list = append(list, c.objects[oid])
	}
	return list
}

// run writes down what controllers change, once a second at most.
func (c *control) run(ctx context.Context) {
	pause := time.Second
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-c.wake:
			select {
			case <-ctx.Done():
			case <-time.After(pause):
			}
			if pause = time.Second; !c.save() {
				pause = time.Minute
				c.keep() // the disk may be full: try again
			}
		}
	}
	select {
	case <-c.wake:
		c.save()
	default:
	}
}

func (c *control) keep() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *control) save() bool {
	if c.file == "" {
		return true
	}
	c.mu.Lock()
	list := map[string]*ncKept{}
	for path, k := range c.kept {
		if *k != (ncKept{}) {
			list[path] = k
		}
	}
	b, err := json.MarshalIndent(list, "", "  ")
	c.mu.Unlock()
	if err == nil {
		err = writeFile(c.file, append(b, '\n'))
	}
	if err != nil {
		calmLog.print("NMOS", "the labels of the controllers cannot be saved: "+err.Error())
	}
	return err == nil
}

// ---- the streams ----

// ncStream is a sender or receiver as the node has it now.
type ncStream struct {
	id, label string
	sender    bool
	active    bool
	again     bool // it was activated since the last time, perhaps without a change
}

// follow keeps one monitor for each sender and receiver.
func (c *control) follow(list []ncStream, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.change(func() {
		have := map[string]*ncObject{}
		for _, o := range c.members() {
			if o.monitor != nil {
				have[o.stream] = o
			}
		}
		for _, s := range list {
			kind, class := "receiver", ncReceiverMonitor
			if s.sender {
				kind, class = "sender", ncSenderMonitor
			}
			what := "How the " + kind + " " + s.label + " is doing"
			o := have[s.id]
			delete(have, s.id)
			if o == nil {
				o = c.add(kind+"-"+s.id, class, what)
				o.stream, o.monitor = s.id, newMonitor()
				o.monitor.auto = !o.kept.Manual
				if o.kept.Delay != nil {
					o.monitor.delay = min(max(*o.kept.Delay, 0), ncMostDelay)
				}
				o.monitor.link.level = healthGood // it has no other value until somebody looks
			}
			o.description = what
			if s.active && (s.again || !o.monitor.active) {
				o.monitor.activate(now)
			} else if !s.active && o.monitor.active {
				o.monitor.deactivate()
			}
		}
		for _, o := range have {
			delete(c.objects, o.oid)
			c.order = slices.DeleteFunc(c.order, func(oid int) bool { return oid == o.oid })
			for x := range c.clients {
				delete(x.wants, o.oid)
			}
			if *o.kept == (ncKept{}) {
				delete(c.kept, o.path())
			}
		}
	})
}

// look brings the monitors up to date.
func (c *control) look(now time.Time, health func(stream string) NMOSHealth) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.change(func() {
		for _, o := range c.objects {
			if o.monitor != nil {
				o.monitor.see(health(o.stream), now)
			}
		}
	})
}

// change does something and tells the subscribers what is different then:
// everything together in one message, since the overall status belongs to the
// others.
func (c *control) change(do func()) {
	before := map[int]map[elementID]any{}
	for x := range c.clients {
		for oid := range x.wants {
			if o := c.objects[oid]; o != nil && before[oid] == nil {
				before[oid] = c.watched(o)
			}
		}
	}
	do()
	for oid, was := range before {
		o := c.objects[oid]
		if o == nil {
			continue
		}
		now := c.watched(o)
		var ids []elementID
		for id := range now {
			if !reflect.DeepEqual(now[id], was[id]) {
				ids = append(ids, id)
			}
		}
		slices.SortFunc(ids, func(a, b elementID) int { return cmp.Or(a.Level-b.Level, a.Index-b.Index) })
		for _, id := range ids {
			for x := range c.clients {
				if x.wants[oid] {
					x.pile = append(x.pile, obj{"oid": oid, "eventId": elementID{1, 1},
						"eventData": obj{"propertyId": id, "changeType": 0, "value": now[id], "sequenceItemIndex": nil}})
				}
			}
		}
	}
	for x := range c.clients {
		if x.pile != nil {
			x.tell(obj{"messageType": 2, "notifications": x.pile})
			x.pile = nil
		}
	}
}

func (x *ncClient) tell(v any) {
	if b, err := json.Marshal(v); err == nil {
		x.ws.tell(b)
	}
}

// ---- the clients ----

// serve takes over a request for the control protocol.
func (c *control) serve(w http.ResponseWriter, r *http.Request, rights *ncRights) {
	if c.open.Add(1) > controlMost {
		c.open.Add(-1)
		nmosFail(w, refuse(http.StatusServiceUnavailable, "too many controllers are connected"))
		return
	}
	defer c.open.Add(-1)
	node := r.Context() // it ends with the node: with other settings a controller may have other rights
	ws, err := openWebSocket(w, r)
	if err != nil {
		if !errors.Is(err, errHijacked) {
			nmosFail(w, err)
		}
		return
	}
	defer ws.end(1011, "internal error") // changes nothing when it has ended already
	x := &ncClient{ws: ws, who: r.RemoteAddr, rights: rights, wants: map[int]bool{}}
	if rights != nil && !rights.until.IsZero() {
		t := time.AfterFunc(time.Until(rights.until), func() { ws.end(1008, "the token is not valid any more") })
		defer t.Stop()
	}
	stop := context.AfterFunc(node, func() { ws.end(1001, "the settings changed") })
	defer stop()
	c.mu.Lock()
	c.clients[x] = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.clients, x)
		c.mu.Unlock()
	}()
	for {
		text, err := ws.read()
		if err != nil {
			return
		}
		ws.answer(c.handle(x, text))
	}
}

// ncCommand is a command whose form is right.
type ncCommand struct {
	handle, oid int
	method      elementID
	arguments   map[string]json.RawMessage
}

func parseCommands(raw json.RawMessage) ([]ncCommand, error) {
	var in []struct {
		Handle, Oid *int
		MethodId    *struct{ Level, Index *int }
		Arguments   map[string]json.RawMessage
	}
	if json.Unmarshal(raw, &in) != nil || in == nil {
		return nil, errors.New("commands must be a list, each with handle, oid and methodId")
	}
	var list []ncCommand
	for _, x := range in {
		switch m := x.MethodId; {
		case x.Handle == nil || *x.Handle < 1 || *x.Handle > 65535:
			return nil, errors.New("handle must be a number from 1 to 65535")
		case x.Oid == nil || *x.Oid < 1:
			return nil, errors.New("oid must be a number from 1 on")
		case m == nil || m.Level == nil || m.Index == nil || *m.Level < 1 || *m.Index < 1:
			return nil, errors.New("methodId needs level and index")
		default:
			list = append(list, ncCommand{*x.Handle, *x.Oid, elementID{*m.Level, *m.Index}, x.Arguments})
		}
	}
	return list, nil
}

// handle answers a message.
func (c *control) handle(x *ncClient, text []byte) []byte {
	fail := func(err error) []byte {
		b, _ := json.Marshal(obj{"messageType": 5, "status": ncBadCommand, "errorMessage": err.Error()})
		return b
	}
	var in struct {
		MessageType   *int
		Commands      json.RawMessage
		Subscriptions *[]int
	}
	if err := json.Unmarshal(text, &in); err != nil {
		return fail(errors.New("this message cannot be read"))
	}
	switch {
	case in.MessageType == nil:
		return fail(errors.New("messageType is missing"))
	case *in.MessageType == 0:
		list, err := parseCommands(in.Commands)
		if err != nil {
			return fail(err)
		}
		return c.commands(x, list)
	case *in.MessageType == 3:
		if in.Subscriptions == nil {
			return fail(errors.New("subscriptions must be a list of object IDs"))
		}
		b, _ := json.Marshal(obj{"messageType": 4, "subscriptions": c.subscribe(x, *in.Subscriptions)})
		return b
	}
	return fail(errors.New("this messageType is not for a device"))
}

func (c *control) subscribe(x *ncClient, oids []int) []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	x.wants = map[int]bool{}
	list := []int{}
	for _, oid := range oids {
		if o := c.objects[oid]; o != nil && !x.wants[oid] && x.rights.may(false, o.path()) {
			x.wants[oid] = true
			list = append(list, oid)
		}
	}
	return list
}

func (c *control) commands(x *ncClient, list []ncCommand) []byte {
	responses, size := []json.RawMessage{}, 0
	for _, q := range list {
		result := obj{"status": ncOK}
		if value, has, err := c.command(x, q, size); err != nil {
			e := ncError{500, err.Error()}
			errors.As(err, &e)
			result = obj{"status": e.status, "errorMessage": e.text}
		} else if has {
			result["value"] = value
		}
		b, _ := json.Marshal(obj{"handle": q.handle, "result": result})
		responses, size = append(responses, b), size+len(b)
	}
	b, _ := json.Marshal(obj{"messageType": 1, "responses": responses})
	return b
}

// command carries out one. The value is copied before the lock is given back.
func (c *control) command(x *ncClient, q ncCommand, size int) (value json.RawMessage, has bool, err error) {
	if size > controlAnswer {
		return nil, false, ncFail(413, "the answer is too large, ask for less in one message")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	o := c.objects[q.oid]
	if o == nil {
		return nil, false, ncFail(ncBadOid, "there is no object %d", q.oid)
	}
	// Reading a property needs the right to read, every other method the right to write (BCP-003-02).
	reads := q.method.Level == 1 && slices.Contains([]int{1, 3, 7}, q.method.Index)
	if !x.rights.may(!reads, o.path()) {
		return nil, false, ncFail(ncUnauthorized, "the token does not allow this")
	}
	var v any
	do := func() { v, has, err = c.invoke(o, q.method, q.arguments) }
	if reads {
		do()
	} else {
		c.change(do)
		if x.rights != nil {
			what := "done"
			if err != nil {
				what = err.Error()
			}
			log.Printf("NMOS access: %s used method %dm%d of %s: %s", x.who, q.method.Level, q.method.Index, o.path(), what)
		}
	}
	if err != nil || !has {
		return nil, false, err
	}
	value, err = json.Marshal(v)
	return value, true, err
}
