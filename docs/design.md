# Design

## Layers

```
cmd/vmkit                      command line
deploy   winpe (session)       work that spans host and guest
vm       agent                 a machine from outside / from inside
hyperv, qemu    transport      backends / channels
disk  wim  iso                 files, without a machine
```

Everything above `vm` uses only its interfaces. A new hypervisor implements
`vm.Host` and `vm.Machine`, and returns a `transport.Dialer` for the agent.
Things that not every hypervisor has (screen, keyboard, guest information) are
separate interfaces, and `Host.Capabilities` tells at run time what works.

## Agent protocol

```
channel      hvsock, vsock, virtio-serial
link         frames with checksum and a session number
yamux        many streams
stream       one request: a JSON header, then chunks
```

A virtio-serial port is a pipe that survives both ends. When a host program dies
in the middle of a message, the next one finds the rest of it in the pipe.
`internal/link` finds the start of its own session in such data and drops the
rest. It is used on all channels, to have one code path.

QEMU (8.2 and 11.2 at least) loses a write of the guest that is under way when
the host closes the socket of a virtio-serial port, and the Windows driver can
neither complete nor cancel it then. Therefore the host says goodbye and closes
only after the guest answered that it writes no more. When the host program is
killed, the guest notices at the next connection that it cannot write, leaves the
lost write alone and goes on with the same open file. This takes about 3 seconds.
Each lost write occupies one of the 128 entries of the driver's queue until the
guest restarts, and the agent's process cannot end completely before that.
A shutdown through ACPI may not be enough: with fast startup, Windows saves the
state of its drivers and brings it back. A restart, `vmkit stop` with a working
agent, or `vmkit stop --force` is.

The Windows driver of vsock, up to 0.1.302 at least, does not wait when the host's
receive buffer is full: a send on a blocking socket fails with an undocumented
code. The agent tries again. A write that fails in any other way closes the
channel, because the other side would wait for the rest of the frame.

Commands run in a job object. When the client goes away, the command and its
children are stopped.

## Hyper-V

vmkit calls the WMI classes of Hyper-V through COM (`internal/wmi`), and reads the
event log through `wevtapi.dll`. It starts no PowerShell on the host, which may be
blocked or restricted there by a policy. The key for a virtual TPM comes from
WMI, too (`root\Microsoft\Windows\Hgs`); the cmdlets for it only wrap these classes.

Every call makes its own connection. That takes 2 ms, and there is no state to
get old or to repair after the WMI service restarted.

Calls end with their context even if Hyper-V hangs. On Windows 10, the first
machine after Hyper-V was enabled can take minutes to create, because its
management service is busy (seen in 22H2 inside a machine): use a long limit.

## QEMU

vmkit starts QEMU itself. A machine is a directory with `vm.json`, disks, UEFI
variables, TPM state and sockets.

A snapshot freezes the disk files and puts a qcow2 file on top of each. It copies
the UEFI variables and the TPM state, so BitLocker and boot entries match the
disk. Deleting a snapshot merges files that no other snapshot needs. Snapshots
need a machine that is off.

Disks are on SATA and the network card is an e1000e by default, because Windows
and PE have drivers for them.

## Windows PE as the tool box

`bcdboot`, `dism` and the registry are used in PE inside the machine, not
reimplemented on the host. That gives the same result from Windows and Linux
hosts, with the versions that belong to the Windows that is installed.

PE is on an ISO, so it is read-only, needs no changes to the machine's disks and
works the same way with all hypervisors.

The boot.wim is edited in place: new files and metadata are appended
uncompressed, and the lookup table is replaced. Nothing is mounted, and it takes
about a second.
