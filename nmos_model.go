package main

// The device model of MS-05-02: what a controller sees over the NMOS control
// protocol (IS-12, nmos_control.go). A root block holds the two managers every
// device has, and a monitor for each sender and receiver. The descriptions of
// the classes are the published ones (nmos_model.json).

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

//go:embed nmos_model.json
var modelFile []byte

// elementID names a property, a method or an event: the level is that of the class that has it.
type elementID struct {
	Level int `json:"level"`
	Index int `json:"index"`
}

type ncProperty struct {
	id                 elementID
	readOnly, sequence bool
}

type ncClass struct {
	id         []int
	own        obj // the published description
	properties []ncProperty
	methods    []elementID
}

// The classes and data types of this device, only read.
var ncModel = func() (m struct {
	classes []ncClass // parents first
	types   []obj
}) {
	var file struct {
		Classes, Datatypes []obj
	}
	if err := json.Unmarshal(modelFile, &file); err != nil {
		panic(err)
	}
	m.types = file.Datatypes
	element := func(v any) elementID {
		id := v.(obj)["id"].(obj)
		return elementID{int(id["level"].(float64)), int(id["index"].(float64))}
	}
	for _, own := range file.Classes {
		c := ncClass{own: own}
		for _, n := range own["classId"].([]any) {
			c.id = append(c.id, int(n.(float64)))
		}
		for _, p := range own["properties"].([]any) {
			c.properties = append(c.properties, ncProperty{element(p), p.(obj)["isReadOnly"] == true, p.(obj)["isSequence"] == true})
		}
		for _, x := range own["methods"].([]any) {
			c.methods = append(c.methods, element(x))
		}
		m.classes = append(m.classes, c)
	}
	return m
}()

func ncClassOf(id []int) *ncClass {
	for i := range ncModel.classes {
		if slices.Equal(ncModel.classes[i].id, id) {
			return &ncModel.classes[i]
		}
	}
	return nil
}

// ncLine gives a class and all it is derived from, the oldest first.
func ncLine(id []int) (line []*ncClass) {
	for n := 1; n <= len(id); n++ {
		if c := ncClassOf(id[:n]); c != nil {
			line = append(line, c)
		}
	}
	return line
}

func ncDescriptor(id []int, inherited bool) obj {
	c := ncClassOf(id)
	if c == nil {
		return nil
	}
	if !inherited {
		return c.own
	}
	d := maps.Clone(c.own)
	for _, what := range []string{"properties", "methods", "events"} {
		all := []any{}
		for _, x := range ncLine(id) {
			all = append(all, x.own[what].([]any)...)
		}
		d[what] = all
	}
	return d
}

func ncType(name string, inherited bool) obj {
	i := slices.IndexFunc(ncModel.types, func(t obj) bool { return t["name"] == name })
	if i < 0 {
		return nil
	}
	t := ncModel.types[i]
	parent, _ := t["parentType"].(string)
	own, fields := t["fields"].([]any) // a string of its own kind has a parent too, but no fields
	if !inherited || parent == "" || !fields {
		return t
	}
	d := maps.Clone(t)
	above, _ := ncType(parent, true)["fields"].([]any)
	d["fields"] = slices.Concat(above, own)
	return d
}

// ---- the objects ----

var (
	ncBlock           = []int{1, 1}
	ncDeviceManager   = []int{1, 3, 1}
	ncClassManager    = []int{1, 3, 2}
	ncReceiverMonitor = []int{1, 2, 2, 1}
	ncSenderMonitor   = []int{1, 2, 2, 2}
)

type ncObject struct {
	oid         int
	role        string
	class       []int
	description string
	kept        *ncKept  // what a controller wrote
	monitor     *monitor // of a sender or receiver
	stream      string   // its NMOS ID
}

// ncKept is what survives a restart. It is stored by the path of the object.
type ncKept struct {
	Label     *string `json:"label,omitempty"`
	Inventory *string `json:"inventory,omitempty"`
	Name      *string `json:"name,omitempty"`
	Purpose   *string `json:"purpose,omitempty"`
	Delay     *int    `json:"delay,omitempty"`
	Manual    bool    `json:"manual,omitempty"` // an activation leaves the counters alone
}

const (
	ncRoot       = 1
	ncMostDelay  = 60  // seconds
	ncMostLetter = 200 // of what a controller may write
)

func (o *ncObject) path() string {
	if o.oid == ncRoot {
		return "root"
	}
	return "root." + o.role
}

func (o *ncObject) constant() bool { return o.oid <= 3 }

func (o *ncObject) owner() any {
	if o.oid == ncRoot {
		return nil
	}
	return ncRoot
}

func (o *ncObject) member() obj {
	return obj{"description": o.description, "role": o.role, "oid": o.oid, "constantOid": o.constant(), "classId": o.class, "userLabel": o.kept.Label, "owner": o.owner()}
}

// property finds a property of the object's class.
func (o *ncObject) property(id elementID) (ncProperty, bool) {
	if id.Level < 1 || id.Level > len(o.class) {
		return ncProperty{}, false
	}
	if c := ncClassOf(o.class[:id.Level]); c != nil {
		if i := slices.IndexFunc(c.properties, func(p ncProperty) bool { return p.id == id }); i >= 0 {
			return c.properties[i], true
		}
	}
	return ncProperty{}, false
}

func (o *ncObject) hasMethod(id elementID) bool {
	if id.Level < 1 || id.Level > len(o.class) {
		return false
	}
	c := ncClassOf(o.class[:id.Level])
	return c != nil && slices.Contains(c.methods, id)
}

var (
	propLabel   = elementID{1, 6}
	propMembers = elementID{2, 2}
	propDelay   = elementID{3, 3}
)

// value reads a property that exists.
func (c *control) value(o *ncObject, id elementID) any {
	switch id.Level {
	case 1:
		switch id.Index {
		case 1:
			return o.class
		case 2:
			return o.oid
		case 3:
			return o.constant()
		case 4:
			return o.owner()
		case 5:
			return o.role
		case 6:
			return o.kept.Label
		case 7:
			if o.monitor == nil {
				return nil
			}
			kind := "receiver"
			if slices.Equal(o.class, ncSenderMonitor) {
				kind = "sender"
			}
			return []obj{{"contextNamespace": "x-nmos", "resource": obj{"resourceType": kind, "id": o.stream}}}
		case 8:
			if o.monitor == nil {
				return nil
			}
			return []obj{{"propertyId": propDelay, "defaultValue": 3, "minimum": 0, "maximum": ncMostDelay, "step": 1}}
		}
	case 2:
		if id == propMembers {
			list := []obj{}
			for _, m := range c.members() {
				list = append(list, m.member())
			}
			return list
		}
		return true // enabled
	}
	switch {
	case o.monitor != nil:
		return o.monitor.value(id)
	case slices.Equal(o.class, ncClassManager):
		if id.Index == 1 {
			list := []obj{}
			for _, x := range ncModel.classes {
				list = append(list, x.own)
			}
			return list
		}
		return ncModel.types
	}
	switch id.Index { // the device manager
	case 1:
		return "v1.0.0"
	case 2:
		return obj{"name": "DHPKE", "organizationId": nil, "website": "https://github.com/DHPKE/PolytronWebstreamer"}
	case 3:
		return obj{"name": "Polytron Webstreamer", "key": "PolytronWebstreamer", "revisionLevel": "1", "brandName": nil, "uuid": nil, "description": nil}
	case 4:
		return c.serial
	case 5:
		return o.kept.Inventory
	case 6:
		return o.kept.Name
	case 7:
		return o.kept.Purpose
	case 8:
		return obj{"generic": 1, "deviceSpecificDetails": nil} // normal operation
	case 9:
		return 0 // the reason of the last start is not known
	}
	return nil
}

// value reads what the monitoring classes add.
func (m *monitor) value(id elementID) any {
	if id.Level == 3 {
		return []any{m.overall, m.message, m.delay}[id.Index-1]
	}
	if d := id.Index - 1; d < 9 {
		return m.domains()[d/3].value(d % 3)
	}
	switch id.Index {
	case 10:
		return m.source
	case 14:
		return m.auto
	}
	return m.essence.value(id.Index - 11)
}

func (d *domain) value(i int) any { return []any{d.level, d.message, d.worse}[i] }

// watched are the properties of an object that change by themselves or by a controller.
func (c *control) watched(o *ncObject) map[elementID]any {
	list := map[elementID]any{}
	add := func(level, from, to int) {
		for i := from; i <= to; i++ {
			list[elementID{level, i}] = c.value(o, elementID{level, i})
		}
	}
	add(1, 6, 6)
	switch {
	case o.monitor != nil:
		add(3, 1, 3)
		add(4, 1, 14)
	case slices.Equal(o.class, ncDeviceManager):
		add(3, 5, 7)
	case o.oid == ncRoot:
		add(2, 2, 2)
	}
	return list
}

// ---- answers ----

// ncError is a result that is no success, with a status of NcMethodStatus.
type ncError struct {
	status int
	text   string
}

func (e ncError) Error() string { return e.text }

func ncFail(status int, format string, a ...any) error {
	return ncError{status, fmt.Sprintf(format, a...)}
}

const (
	ncOK             = 200
	ncBadCommand     = 400
	ncUnauthorized   = 401
	ncBadOid         = 404
	ncReadonly       = 405
	ncInvalidRequest = 406
	ncOutOfBounds    = 414
	ncParameter      = 417
	ncNoMethod       = 501
	ncNoProperty     = 502
)

// arguments reads those of a method. All of them must be there, and no others matter.
func arguments(raw map[string]json.RawMessage, to map[string]any) error {
	for name, v := range to {
		r, ok := raw[name]
		if _, free := v.(*json.RawMessage); !ok || !free && (bytes.Equal(r, []byte("null")) || json.Unmarshal(r, v) != nil) {
			return ncFail(ncParameter, "the argument %s is missing or not right", name)
		}
		if free, ok := v.(*json.RawMessage); ok {
			*free = r
		}
	}
	return nil
}

// invoke carries out a method. It returns a value when the method has one.
func (c *control) invoke(o *ncObject, method elementID, raw map[string]json.RawMessage) (value any, has bool, err error) {
	if !o.hasMethod(method) {
		return nil, false, ncFail(ncNoMethod, "this object has no such method")
	}
	switch {
	case method.Level == 1:
		return c.generic(o, method.Index, raw)
	case method.Level == 2: // of a block, which is the root
		return c.find(method.Index, raw)
	case method.Level == 3: // of the class manager
		var inherited bool
		var d obj
		if method.Index == 1 {
			var id []int
			if err := arguments(raw, map[string]any{"classId": &id, "includeInherited": &inherited}); err != nil {
				return nil, false, err
			}
			d = ncDescriptor(id, inherited)
		} else {
			var name string
			if err := arguments(raw, map[string]any{"name": &name, "includeInherited": &inherited}); err != nil {
				return nil, false, err
			}
			d = ncType(name, inherited)
		}
		if d == nil {
			return nil, false, ncFail(ncParameter, "this device has nothing of that name")
		}
		return d, true, nil
	}
	m, receiver := o.monitor, slices.Equal(o.class, ncReceiverMonitor)
	if method.Index == 3 || method.Index == 2 && !receiver {
		m.reset()
		m.sum()
		return nil, false, nil
	}
	return m.counters(receiver, method.Index == 2), true, nil
}

// counters are what the counting methods of a monitor give.
func (m *monitor) counters(receiver, late bool) []obj {
	t := m.counted()
	counter := func(name string, value uint64, what string) obj {
		return obj{"name": name, "value": value, "description": what}
	}
	if late {
		return []obj{counter("late", t.Late, "Packets that came when they could not be used any more")}
	}
	list := []obj{}
	if receiver {
		list = append(list, counter("lost", t.Lost, "Packets that never came or could not be used"))
	} else {
		list = append(list, counter("late", t.Late, "Pictures that were sent late or not at all"))
	}
	for k, used := range t.Paths {
		if used && receiver && t.Paths[1-k] {
			list = append(list, counter("lost_"+healthPaths[k], t.Path[k], "Packets the "+healthPaths[k]+" network lost, before the other one helped"))
		} else if used && !receiver {
			list = append(list, counter("unsent_"+healthPaths[k], t.Path[k], "Packets the "+healthPaths[k]+" network did not take"))
		}
	}
	return list
}

func (c *control) generic(o *ncObject, method int, raw map[string]json.RawMessage) (value any, has bool, err error) {
	var id elementID
	var index int
	var new json.RawMessage
	want := map[string]any{"id": &id}
	if method == 3 || method == 4 || method == 6 {
		want["index"] = &index
	}
	if method == 2 || method == 4 || method == 5 {
		want["value"] = &new
	}
	if err := arguments(raw, want); err != nil {
		return nil, false, err
	}
	p, ok := o.property(id)
	if !ok {
		return nil, false, ncFail(ncNoProperty, "this object has no such property")
	}
	if writes := method == 2 || method == 4 || method == 5 || method == 6; writes && p.readOnly {
		return nil, false, ncFail(ncReadonly, "this property can only be read")
	}
	if method == 1 {
		return c.value(o, id), true, nil
	}
	if method == 2 {
		return nil, false, c.set(o, id, new)
	}
	if !p.sequence { // the ones that are can only be read
		return nil, false, ncFail(ncInvalidRequest, "this property is no sequence")
	}
	v := reflect.ValueOf(c.value(o, id))
	if method == 7 {
		if !v.IsValid() {
			return nil, true, nil
		}
		return v.Len(), true, nil
	}
	if !v.IsValid() || index < 0 || index >= v.Len() {
		return nil, false, ncFail(ncOutOfBounds, "there is no item %d", index)
	}
	return v.Index(index).Interface(), true, nil
}

// set writes a property that can be written.
func (c *control) set(o *ncObject, id elementID, raw json.RawMessage) error {
	k := o.kept
	var to **string
	switch {
	case id == propLabel:
		to = &k.Label
	case id.Level == 2:
		return ncFail(ncInvalidRequest, "a monitor is always enabled")
	case id == propDelay && o.monitor != nil:
		var n *float64
		if json.Unmarshal(raw, &n) != nil || n == nil || *n != math.Trunc(*n) || *n < 0 || *n > ncMostDelay {
			return ncFail(ncParameter, "the delay must be between 0 and %d seconds", ncMostDelay)
		}
		o.monitor.delay = int(*n)
		k.Delay = ptr(int(*n))
	case o.monitor != nil: // autoResetCountersAndMessages
		var on *bool
		if json.Unmarshal(raw, &on) != nil || on == nil {
			return ncFail(ncParameter, "this must be true or false")
		}
		o.monitor.auto = *on
		k.Manual = !*on
	default:
		to = []**string{&k.Inventory, &k.Name, &k.Purpose}[id.Index-5]
	}
	if to != nil {
		var text *string
		if json.Unmarshal(raw, &text) != nil || text != nil && utf8.RuneCountInString(*text) > ncMostLetter {
			return ncFail(ncParameter, "this must be a text of at most %d characters, or null", ncMostLetter)
		}
		*to = text
	}
	c.keep()
	return nil
}

// find carries out the methods of the root block. It holds no other blocks,
// so that searching deeper changes nothing.
func (c *control) find(method int, raw map[string]json.RawMessage) (any, bool, error) {
	var deeper, exact, whole, derived bool
	var path []string
	var role string
	var class []int
	want := map[int]map[string]any{
		1: {"recurse": &deeper},
		2: {"path": &path},
		3: {"role": &role, "caseSensitive": &exact, "matchWholeString": &whole, "recurse": &deeper},
		4: {"classId": &class, "includeDerived": &derived, "recurse": &deeper},
	}[method]
	if err := arguments(raw, want); err != nil {
		return nil, false, err
	}
	if method == 2 && len(path) == 0 || method == 3 && role == "" || method == 4 && len(class) == 0 {
		return nil, false, ncFail(ncParameter, "there is nothing to look for")
	}
	fits := func(o *ncObject) bool {
		switch method {
		case 2:
			return len(path) == 1 && path[0] == o.role
		case 3:
			a, b := o.role, role
			if !exact {
				a, b = strings.ToLower(a), strings.ToLower(b)
			}
			return a == b || !whole && strings.Contains(a, b)
		case 4:
			return slices.Equal(o.class, class) || derived && len(o.class) > len(class) && slices.Equal(o.class[:len(class)], class)
		}
		return true
	}
	list := []obj{}
	for _, m := range c.members() {
		if fits(m) {
			list = append(list, m.member())
		}
	}
	if method == 2 && len(list) == 0 {
		return nil, false, ncFail(ncBadOid, "there is nothing at this path")
	}
	return list, true, nil
}
