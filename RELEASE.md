Official NFSv3 Storage Provider for Integrated Recorder on Linux amd64 and arm64.

- Configure a private IPv4 server or hostname, an absolute NFS export and an optional existing subdirectory.
- Uses NFSv3 over TCP with AUTH_SYS, stable writes, atomic replacement and range reads. No container mount privileges required.
- Compatible with the physical storage.local recording layout and deletion records. Switching a populated archive requires a Core version with explicit same-archive adoption. Never force a switch or run two writers.
- Requires a trusted network and a server that accepts the Recorder UID/GID and source port. NFSv4, Kerberos and transport encryption are not included.

See the [setup and transition guide](https://github.com/integrated-recorder/storage.nfs/blob/v0.1.0/README.md).
