# vmkit

vmkit creates virtual machines, installs Windows in them, runs programs and
moves files inside them, and edits their disks. It works with **Hyper-V** on
Windows and **QEMU/KVM** on Linux, and is both a command and a Go library.

It also works inside **Windows PE**: the same agent runs in PE and in an
installed Windows, so partitioning, `dism` and `bcdboot` can be scripted from
the host the same way as anything else.

```console
$ vmkit create w11 --cpus 4 --memory 4096 --disk 64G --tpm
$ vmkit install w11 --iso Win11.iso --edition Professional \
      --user me --password secret --auto-logon
$ vmkit exec w11 --ps 'Get-ComputerInfo | Select-Object OsBuildNumber'
$ vmkit push w11 ./tools 'C:\Tools'
$ vmkit snapshot create w11 clean
$ vmkit screen w11 screen.png
```

## Install

```console
$ go build ./cmd/vmkit
$ GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./cmd/vmkit-agent
```

Keep `vmkit-agent.exe` next to `vmkit`, or set its path in the configuration.

| Host | Needs |
|---|---|
| Windows | Hyper-V (only its services; PowerShell is not needed), administrator rights |
| Linux | QEMU, `qemu-img`, OVMF; `swtpm` for a TPM; for disks also `qemu-nbd`, root, and `ntfs-3g` or a kernel with `ntfs3` |
| Guests of QEMU | the [virtio-win](https://github.com/virtio-win/virtio-win-pkg-scripts) ISO for the agent's channel; `vsock` needs one with `viosock` (0.1.302 has it, 0.1.271 does not) |

## Commands

| | |
|---|---|
| `list` `info` `create` `start` `stop` `delete` `adopt` `host` | machines |
| `snapshot list/create/rename/revert/delete` | snapshots |
| `drive disk/new/cd/detach/boot` | drives and boot order |
| `events` | warnings and errors that Hyper-V logged about a machine |
| `screen` `keys` `type` | screen and keyboard, without the agent |
| `exec` `push` `pull` `guest` `wait` | work inside the guest |
| `install` `images` `agent install/update` | install Windows, or the agent into an existing Windows |
| `pe build/start/stop` | Windows PE |
| `disk create/convert/info/ls/put/get/rm` | disks of machines that are off |

`--json` prints results for programs. `exec` streams the output and returns the
exit code of the command. In Git Bash, set `MSYS_NO_PATHCONV=1`: it otherwise
rewrites guest paths such as `/root`.

Machines that vmkit did not create are never changed or deleted. `adopt` a
machine to manage it. (With QEMU, vmkit sees only its own machines.)

### Configuration

`vmkit.json` in the current directory, or in the user's configuration directory
(`%AppData%\vmkit`, `~/.config/vmkit`). Every value is optional and flags win.

```json
{
  "driver": "qemu",
  "storageDir": "/var/lib/vmkit",
  "windowsISO": "/iso/Win11.iso",
  "virtioISO": "/iso/virtio-win.iso",
  "agent": "/usr/lib/vmkit/vmkit-agent.exe",
  "network": "br0",
  "transport": "vsock",
  "ntfs": "ntfs-3g"
}
```

## The agent's channel

The guest listens and the host connects, so the host has no service to run and
the guest needs no network.

| Transport | Host | Guest | Notes |
|---|---|---|---|
| `hvsock` | Hyper-V | nothing to install | the first use registers the service on the host |
| `virtio-serial` | QEMU | vioserial driver | works everywhere; one connection at a time |
| `vsock` | QEMU on Linux with `vhost_vsock` | viosock driver | several connections at the same time |

Choose what a machine has with `create --agent-transport virtio-serial,vsock`,
and what a command uses with `--transport`.

**Security.** Whoever can open the channel controls the guest: the agent runs as
LocalSystem and does not ask for a password. For Hyper-V these are the
administrators of the host. For virtio-serial it is protected by the machine's
directory. A vsock has no owner: every user of the Linux host can connect, so use
virtio-serial on hosts with users you do not trust.

## Windows PE

PE is taken from `sources/boot.wim` of a Windows ISO, or from your own image with
`--boot-wim`. vmkit adds the agent and drivers to a copy, without mounting it and
without the ADK, and writes a new ISO. The result is kept in the cache.

```console
$ vmkit pe start w11 --iso Win11.iso
$ vmkit exec w11 -- bcdboot W:\Windows /s S: /f UEFI
$ vmkit pe stop w11
```

## Disks

On Windows, `.vhdx` and `.vhd` are attached without a drive letter. On Linux,
every format of QEMU is attached with `qemu-nbd` and mounted. `--ntfs` selects
the driver:

| | |
|---|---|
| `auto` | `ntfs-3g` if it is installed, else `ntfs3`, else `ntfs` |
| `ntfs-3g` | FUSE |
| `ntfs3` | in the kernel since 5.15 |
| `ntfs` | in the kernel; can write since 7.1 |

```console
$ vmkit disk put vm:w11 ./unattend.xml 'C:\Windows\Panther\unattend.xml'
$ vmkit --json disk info disk.qcow2
```

- A volume that Windows left hibernated (fast startup) or dirty is refused, not
  forced.
- Do not write to a disk that is the parent of other disks.
- Use PE for the registry, boot files and drivers.

## Library

```go
h, err := host.Open(host.Config{Driver: "qemu", StorageDir: "/var/lib/vmkit"})
m, err := h.Get(ctx, "w11")
d, err := m.Agent(ctx, transport.VSock) // "" = the machine's default
c, err := agent.WaitFor(ctx, d, agent.Installed)
out, err := c.PowerShell(ctx, "Get-Service")
err = c.Upload(ctx, "tools", `C:\Tools`)
```

| Package | |
|---|---|
| `host` | opens a backend |
| `vm` | the interface of the backends; `vm/hyperv`, `vm/qemu` |
| `agent` | client and server of the guest agent |
| `transport` | the channels |
| `winpe` | builds PE and runs sessions in it |
| `deploy` | installs Windows |
| `disk` | creates disks and edits their files |
| `wim`, `iso` | read and edit WIM images, read and write ISO images |

See [docs/design.md](docs/design.md) for how it works and
[docs/proxmox.md](docs/proxmox.md) for the plan for Proxmox VE.

## Tests

`go test ./...` needs nothing. Tests with real machines run when their variables
are set; each test file explains them.

| Variable | |
|---|---|
| `VMKIT_TEST_ISO` | a Windows ISO, for `wim`, `iso`, `winpe` |
| `VMKIT_TEST_AGENT`, `VMKIT_TEST_VIRTIO` | sources for the PE that `winpe` builds |
| `VMKIT_TEST_PE` | a PE ISO to boot, for the backends |
| `VMKIT_TEST_HYPERV`, `VMKIT_TEST_SWITCH` | directory and switch for a Hyper-V machine |
| `VMKIT_TEST_DIR`, `_ACCEL`, `_BUS`, `_TRANSPORT` | QEMU settings |
| `VMKIT_TEST_DISK=1` | attach disks (administrator) |

## What has been tried

| | |
|---|---|
| Hyper-V, Windows 11 host | everything, including `install` of Windows 11 25H2 with a TPM and Secure Boot |
| QEMU 11.2, Windows host (WHPX) | PE, `install` of Windows 11 25H2 with virtio disk and network, over virtio-serial |
| QEMU 8.2 with KVM, Ubuntu 24.04 host | `install` of Windows 11 25H2 with a TPM, over vsock and over virtio-serial; files, commands, snapshots; hundreds of transfers over vsock; disks with `ntfs-3g` and `ntfs3` |
| QEMU with KVM, Debian 13 host (nested) | PE over vsock and virtio-serial, disks with `ntfs-3g` and `ntfs3` |

Not tried yet: the kernel's `ntfs` driver, bridges and Secure Boot with QEMU, and
guests older than Windows 11. In the nested Debian host, Windows PE hung or
crashed under load over both channels; this was not seen on real hardware.

## License

Apache-2.0
