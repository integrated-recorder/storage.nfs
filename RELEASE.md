Official NFS Storage Provider 0.2.1 for Linux amd64 and arm64.

This patch fixes intermittent NFSv3 connection failures during NFSv4 archive handoff. If another client holds the first twelve source ports, the provider now checks the rest of its reserved range before using an ephemeral port. No server export permission changes are needed for this fix. The operating system must still permit the process to bind a reserved port when the server requires one.

- Choose NFSv3 or NFSv4.0, 4.1 or 4.2 in the existing Storage instance form. Existing configurations keep NFSv3 and AUTH_SYS.
- NFSv4 supports AUTH_SYS, Kerberos authentication (krb5), integrity (krb5i) and privacy (krb5p). Configure the NFS server FQDN, v4 export, Kerberos user@REALM, KDC and secret password over HTTPS. No container mount privileges are required.
- Requires a Kerberos-enabled server and matching principal, clock and permission mapping. A NAS local password alone is insufficient. No authentication downgrade.
- Storage Protocol v1 and the on-disk recording layout are unchanged. Updating the plugin keeps the current protocol. Do not force a populated archive switch.
- Core v0.2.7 does not forward v4 settings for capacity checks and excludes secret-bearing NFS sets from capacity, archive adoption and live plugin replacement. Review the [setup and compatibility guide](https://github.com/integrated-recorder/storage.nfs/blob/v0.2.1/README.md) before switching an existing installation.

The release workflow checks real kernel NFS and MIT Kerberos, v0.1.0 archive bytes, reserved port contention, Core conformance and the browser workflow. Run the executable with `--licenses` for third-party notices.
