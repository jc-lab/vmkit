//go:build windows

package hyperv

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jc-lab/vmkit/internal/wmi"
	"github.com/jc-lab/vmkit/vm"
)

// The WMI classes of Hyper-V come with its services. A machine is a
// Msvm_ComputerSystem; its settings, and those of each snapshot, are a
// Msvm_VirtualSystemSettingData. Disks and CDs consist of a drive on a
// controller and a medium in the drive.
const (
	namespace = `root\virtualization\v2`

	management = "Msvm_VirtualSystemManagementService"
	snapshots  = "Msvm_VirtualSystemSnapshotService"
	security   = "Msvm_SecurityService"

	computer   = "Msvm_ComputerSystem"
	settings   = "Msvm_VirtualSystemSettingData"
	resource   = "Msvm_ResourceAllocationSettingData"
	storage    = "Msvm_StorageAllocationSettingData"
	processor  = "Msvm_ProcessorSettingData"
	memory     = "Msvm_MemorySettingData"
	protection = "Msvm_SecuritySettingData"
)

var errUnavailable = errors.New("Hyper-V is not available: it is not enabled, or administrator rights are missing")

type conn struct{ *wmi.Conn }

// do connects to Hyper-V and runs f.
func do(ctx context.Context, f func(c conn) error) error {
	err := wmi.Do(ctx, namespace, func(c *wmi.Conn) error { return f(conn{c}) })
	if errors.Is(err, wmi.ErrInvalidNamespace) {
		return errUnavailable
	}
	return err
}

func (c conn) find(class, where string) ([]*wmi.Object, error) {
	q := "SELECT * FROM " + class
	if where != "" {
		q += " WHERE " + where
	}
	return c.Query(q)
}

func first(l []*wmi.Object, err error) (*wmi.Object, error) {
	if err == nil && len(l) == 0 {
		err = vm.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return l[0], nil
}

func (c conn) service(class string) (*wmi.Object, error) {
	o, err := first(c.find(class, ""))
	if errors.Is(err, vm.ErrNotFound) {
		return nil, errUnavailable
	}
	return o, err
}

func (c conn) machine(id string) (*wmi.Object, error) {
	return first(c.find(computer, "Name = "+wmi.Quote(id)))
}

// settings are those of a machine or a snapshot.
func (c conn) settings(id string) (*wmi.Object, error) {
	return first(c.find(settings, "InstanceID = "+wmi.Quote("Microsoft:"+id)))
}

func related(o *wmi.Object, class string) (*wmi.Object, error) { return first(o.Related(class)) }

// template is an object with the defaults for a new device.
func (c conn) template(class, kind string) (*wmi.Object, error) {
	return first(c.find(class, "ResourceSubType = "+wmi.Quote("Microsoft:Hyper-V:"+kind)+" AND InstanceID LIKE '%Default'"))
}

const invalidState = 32775

// call runs a method and waits for its job.
func (c conn) call(o *wmi.Object, method string, args map[string]any) (*wmi.Object, error) {
	r, err := o.Call(method, args)
	if err != nil {
		return nil, err
	}
	switch code := r.Int("ReturnValue"); code {
	case 0:
		return r, nil
	case 4096:
		return r, c.wait(method, r.String("Job"))
	case invalidState:
		return nil, vm.ErrInvalidState
	default:
		return nil, fmt.Errorf("%s failed (%d)", method, code)
	}
}

func (c conn) wait(method, job string) error {
	for {
		j, err := c.Get(job)
		if err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		switch state := j.Int("JobState"); {
		case state >= 2 && state < 7: // new, waiting or at work
		case state == 7, state == 32768: // done, done with warnings
			return nil
		case j.Int("ErrorCode") == invalidState:
			return vm.ErrInvalidState
		case j.String("ErrorDescription") != "":
			return errors.New(strings.TrimSpace(j.String("ErrorDescription")))
		default:
			return fmt.Errorf("%s failed (%d)", method, j.Int("ErrorCode"))
		}
		if err := c.sleep(50 * time.Millisecond); err != nil {
			return err
		}
	}
}

func (c conn) sleep(d time.Duration) error {
	select {
	case <-c.Context().Done():
		return c.Context().Err()
	case <-time.After(d):
		return nil
	}
}

// invoke calls a method of a service with one embedded object.
func (c conn) invoke(service, method, arg string, o *wmi.Object, more map[string]any) (*wmi.Object, error) {
	svc, err := c.service(service)
	if err != nil {
		return nil, err
	}
	text, err := o.Text()
	if err != nil {
		return nil, err
	}
	args := map[string]any{arg: text}
	if strings.HasSuffix(arg, "ResourceSettings") {
		args[arg] = []string{text}
	}
	for k, v := range more {
		args[k] = v
	}
	return c.call(svc, method, args)
}

// saveMachine stores changed settings of a machine or a snapshot, saveDevice
// those of a device.
func (c conn) saveMachine(set *wmi.Object) error {
	_, err := c.invoke(management, "ModifySystemSettings", "SystemSettings", set, nil)
	return err
}

func (c conn) saveDevice(o *wmi.Object, values map[string]any) error {
	if err := o.SetAll(values); err != nil {
		return err
	}
	_, err := c.invoke(management, "ModifyResourceSettings", "ResourceSettings", o, nil)
	return err
}

// addDevice adds a device made from a template with other values.
func (c conn) addDevice(set *wmi.Object, class, kind string, values map[string]any) (*wmi.Object, error) {
	o, err := c.template(class, kind)
	if err != nil {
		return nil, fmt.Errorf("defaults of %s: %w", kind, err)
	}
	if err := o.SetAll(values); err != nil {
		return nil, err
	}
	r, err := c.invoke(management, "AddResourceSettings", "ResourceSettings", o, map[string]any{"AffectedConfiguration": set.Path()})
	if err != nil {
		return nil, err
	}
	made := r.Strings("ResultingResourceSettings")
	if len(made) != 1 {
		return nil, fmt.Errorf("%s: unexpected result", kind)
	}
	return c.Get(made[0])
}

func (c conn) removeDevice(o *wmi.Object) error {
	svc, err := c.service(management)
	if err != nil {
		return err
	}
	_, err = c.call(svc, "RemoveResourceSettings", map[string]any{"ResourceSettings": []string{o.Path()}})
	return err
}

func (c conn) setState(cs *wmi.Object, state int) error {
	if cs.Int("EnabledState") == state {
		return nil
	}
	_, err := c.call(cs, "RequestStateChange", map[string]any{"RequestedState": state})
	return err
}

// instanceID takes the InstanceID out of the path of an object.
func instanceID(path string) string {
	_, id, ok := strings.Cut(path, `InstanceID="`)
	if !ok {
		return ""
	}
	return strings.ReplaceAll(strings.TrimSuffix(id, `"`), `\\`, `\`)
}

// settingsID is the ID of the machine or snapshot that a path or an InstanceID
// belongs to.
func settingsID(s string) string {
	if strings.Contains(s, `InstanceID="`) {
		s = instanceID(s)
	}
	return strings.ToLower(strings.TrimPrefix(s, "Microsoft:"))
}

func isGeneration1(set *wmi.Object) bool {
	return strings.HasSuffix(set.String("VirtualSystemSubType"), ":1")
}

func notesOf(set *wmi.Object) string { return strings.Join(set.Strings("Notes"), "\n") }

// place is where a drive is attached: "scsi" or "ide", the number of the
// controller, and the place on it.
type place struct {
	bus     string
	ctl, at int
}

func (p place) String() string { return fmt.Sprintf("%s:%d:%d", p.bus, p.ctl, p.at) }

func (p place) compare(q place) int {
	return cmp.Or(cmp.Compare(p.bus, q.bus), cmp.Compare(p.ctl, q.ctl), cmp.Compare(p.at, q.at))
}

type controller struct {
	place
	size int
	o    *wmi.Object
}

type drive struct {
	vm.Drive
	place
	dev, medium *wmi.Object
}

// drives are sorted by their places.
func drives(set *wmi.Object) ([]drive, []controller, error) {
	res, err := set.Related(resource)
	if err != nil {
		return nil, nil, err
	}
	slices.SortStableFunc(res, func(a, b *wmi.Object) int { return strings.Compare(a.String("InstanceID"), b.String("InstanceID")) })
	var ctls []controller
	byID := map[string]place{}
	scsi := 0
	for _, o := range res {
		c := controller{o: o}
		switch kind := o.String("ResourceSubType"); {
		case strings.HasSuffix(kind, ":Emulated IDE Controller"):
			c.place, c.size = place{bus: "ide", ctl: o.Int("Address")}, 2
		case strings.HasSuffix(kind, ":Synthetic SCSI Controller"):
			c.place, c.size = place{bus: "scsi", ctl: scsi}, 64
			scsi++
		default:
			continue
		}
		ctls = append(ctls, c)
		byID[o.String("InstanceID")] = c.place
	}
	media, err := set.Related(storage)
	if err != nil {
		return nil, nil, err
	}
	inDrive := map[string]*wmi.Object{}
	for _, m := range media {
		inDrive[instanceID(m.String("Parent"))] = m
	}
	var out []drive
	for _, o := range res {
		d := drive{dev: o, medium: inDrive[o.String("InstanceID")], place: byID[instanceID(o.String("Parent"))]}
		switch kind := o.String("ResourceSubType"); {
		case strings.HasSuffix(kind, ":Synthetic Disk Drive"), strings.HasSuffix(kind, ":Physical Disk Drive"):
			d.Kind = vm.Disk
		case strings.HasSuffix(kind, ":Synthetic DVD Drive"):
			d.Kind = vm.CDROM
		default:
			continue
		}
		d.at, _ = strconv.Atoi(o.String("AddressOnParent"))
		d.ID = d.place.String()
		from := o // a physical disk has no medium
		if d.medium != nil {
			from = d.medium
		}
		d.Path = strings.Join(from.Strings("HostResource"), " ")
		out = append(out, d)
	}
	slices.SortStableFunc(out, func(a, b drive) int { return a.compare(b.place) })
	return out, ctls, nil
}

func findDrive(set *wmi.Object, id string) (drive, error) {
	all, _, err := drives(set)
	if err != nil {
		return drive{}, err
	}
	for _, d := range all {
		if d.ID == id {
			return d, nil
		}
	}
	return drive{}, fmt.Errorf("drive %s: %w", id, vm.ErrNotFound)
}

func (c conn) addDrive(set *wmi.Object, kind vm.DriveKind, path string) (vm.Drive, error) {
	drv, med := "Synthetic Disk Drive", "Virtual Hard Disk"
	if kind == vm.CDROM {
		drv, med = "Synthetic DVD Drive", "Virtual CD/DVD Disk"
	}
	all, ctls, err := drives(set)
	if err != nil {
		return vm.Drive{}, err
	}
	var dev *wmi.Object
	if i := slices.IndexFunc(all, func(d drive) bool { return kind == vm.CDROM && d.Kind == kind && d.medium == nil }); i >= 0 {
		dev = all[i].dev
	}
	made := dev == nil
	if made {
		slices.SortFunc(ctls, func(a, b controller) int { return a.compare(b.place) })
		if kind == vm.CDROM && isGeneration1(set) { // CDs go on the second IDE controller
			slices.Reverse(ctls)
		}
		var values map[string]any
	find:
		for _, ct := range ctls {
			for at := range ct.size {
				p := place{ct.bus, ct.ctl, at}
				if !slices.ContainsFunc(all, func(d drive) bool { return d.place == p }) {
					values = map[string]any{"Parent": ct.o.Path(), "AddressOnParent": strconv.Itoa(at)}
					break find
				}
			}
		}
		if values == nil {
			return vm.Drive{}, errors.New("the controllers have no free place for a drive")
		}
		if dev, err = c.addDevice(set, resource, drv, values); err != nil {
			return vm.Drive{}, err
		}
	}
	if path != "" {
		if _, err := c.addDevice(set, storage, med, map[string]any{"Parent": dev.Path(), "HostResource": []string{path}}); err != nil {
			if made {
				_ = c.removeDevice(dev)
			}
			return vm.Drive{}, err
		}
	}
	if all, _, err = drives(set); err != nil {
		return vm.Drive{}, err
	}
	for _, d := range all {
		if d.dev.String("InstanceID") == dev.String("InstanceID") {
			return d.Drive, nil
		}
	}
	return vm.Drive{}, errors.New("the new drive was not found")
}

func (c conn) setBootOrder(id string, ids []string) error {
	set, err := c.settings(id)
	if err != nil {
		return err
	}
	rest := set.Strings("BootSourceOrder")
	var order []string
	for _, i := range ids {
		d, err := findDrive(set, i)
		if err != nil {
			return err
		}
		source := d.dev.String("InstanceID") + `\B`
		rest = slices.DeleteFunc(rest, func(p string) bool {
			if instanceID(p) != source {
				return false
			}
			order = append(order, p)
			return true
		})
	}
	if err := set.Set("BootSourceOrder", append(order, rest...)); err != nil {
		return err
	}
	return c.saveMachine(set)
}

// guardian is the owner of the keys for TPMs that Hyper-V Manager uses, too: a
// pair of certificates of this computer.
const guardian = "UntrustedGuardian"

// keyProtector makes the key that protects the state of a virtual TPM, and its
// owner if there is none yet.
func keyProtector(ctx context.Context, name string) (key []byte, err error) {
	err = wmi.Do(ctx, `root\Microsoft\Windows\Hgs`, func(c *wmi.Conn) error {
		static := func(class, method string, args map[string]any) (*wmi.Object, error) {
			o, err := c.Get(class)
			if err != nil {
				return nil, err
			}
			r, err := o.Call(method, args)
			if err != nil {
				return nil, err
			}
			if n := r.Int("ReturnValue"); n != 0 {
				return nil, fmt.Errorf("%s failed (0x%08x)", method, uint32(n))
			}
			if o = r.Object("cmdletOutput"); o == nil {
				return nil, fmt.Errorf("%s returned nothing", method)
			}
			return o, nil
		}
		l, err := c.Query("SELECT * FROM MSFT_HgsGuardian WHERE Name = " + wmi.Quote(name))
		if err != nil {
			return err
		}
		var owner *wmi.Object
		if len(l) > 0 {
			owner = l[0]
		} else if owner, err = static("MSFT_HgsGuardian", "NewByGenerateCertificates", map[string]any{"Name": name, "GenerateCertificates": true}); err != nil {
			return err
		}
		p, err := static("MSFT_HgsKeyProtector", "NewByGuardians", map[string]any{"Owner": owner, "AllowUntrustedRoot": true, "AllowExpired": false})
		if err != nil {
			return err
		}
		if key = p.Bytes("RawData"); len(key) == 0 {
			return errors.New("it is empty")
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("key protector for the TPM: %w", err)
	}
	return key, nil
}
