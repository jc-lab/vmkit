# Proxmox VE

Not implemented. These notes are from reading documentation and sources; nothing
was run on a node.

## Verdict

Possible. A part of vmkit has to run **on the node, as root**, because the API
alone gives neither a fast channel nor access to disks.

| Need | API with a token | On the node |
|---|---|---|
| create, start, stop, snapshots | yes | yes |
| vsock device | no: `args` can be set only by `root@pam`, not by tokens | `args: -device vhost-vsock-pci,guest-cid=N` |
| own virtio-serial port | no, same reason | controller, chardev and port through `args` |
| guest agent of QEMU | yes, but about 60 KiB per write | yes |
| screen, keys | through the monitor, root | yes |
| edit disks | no | `pvesm path`, then `qemu-nbd` |

## Consequences for the design

- **Two parts.** A control part, and a helper on the node: the same Go program,
  started over SSH. The channel is a `transport.Dialer` that goes through it.
- **virtio-serial is the default**, vsock is opt-in.
- **`args` is shared.** Existing content must be kept and merged.
- **A CID belongs to one machine.** It must be unique on the node and be changed
  after cloning a machine or restoring it next to the original.
- **Disks are volumes, not files.** LVM-thin, ZFS and RBD volumes are block
  devices that must be activated first and released afterwards. `disk.Attach`
  accepts block devices already; activation is missing.
- **Snapshots depend on the storage**, also those of the TPM state. So
  `Capabilities` is asked at run time.
- **Migration ends connections.** Clients have to expect a reset.

## To check on a real node

- that a start through the web interface keeps the devices of `args`
- live migration with a vhost-vsock device
- snapshots of a machine with TPM on each kind of storage
