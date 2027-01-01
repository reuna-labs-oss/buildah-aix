# Buildah on AIX

Build it with `make bin/buildah.aix.ppc64`, or

    GOOS=aix GOARCH=ppc64 CGO_ENABLED=0 go build -tags containers_image_openpgp ./cmd/buildah

Images are kept with the `vfs` storage driver. `COPY`, `ADD`, `commit`, `push`
and `pull` work as on other systems.

## RUN

AIX has no namespaces and no OCI runtime, so `chroot` is the default and the only
isolation. `RUN` and `buildah run` need root, and work like this:

- The command runs in a `namefs` view of the root filesystem of the container.
  AIX binaries need the libraries of the running system, so `/usr` and `/opt`
  are those of the host, read-only. What the image itself has there is hidden
  from the command (there is a warning), but stays in the image. To run `sh`, the
  image needs the links that a system has, such as `/bin` to `/usr/bin` and
  `/lib` to `/usr/lib`.
- `/proc` is the one of the host. `/dev` has `null`, `zero`, `random` and
  `urandom`, and standard input can be a terminal (`buildah run --tty`), but no
  new one is created.
- The network, the process IDs, and the hostname are those of the host. **This
  is no protection against a hostile Containerfile.**
- Volumes and `--mount` of the types `bind`, `cache` and `secret` work, except
  below `/usr` and `/opt`. There is no overlay and no `tmpfs`, so `:O`,
  `--mount=type=tmpfs` and `--mount=type=bind,rw` are refused. A `bind` mount is
  read-only without `rw`.
- When the command ends, or Buildah gets SIGHUP, SIGINT or SIGTERM, all
  processes in its process group are killed and everything is unmounted. If a
  process that left the group keeps a mount busy, the command fails and names
  what is still mounted. Nothing is cleaned up after a SIGKILL. In both cases
  unmount what `mount` shows below `$TMPDIR/buildah*` **before** removing those
  directories, because volumes are mounted there.

What can't be done is refused, and not ignored: other kinds of isolation or
namespaces, `--network=none`, limits of CPU and memory, `--cap-add` and
`--cap-drop`, `--device`, seccomp and AppArmor profiles, SELinux labels, and
`no-new-privileges`. `--sbom` needs a scanner image for AIX, and the presets
have none: use `--sbom-scanner-image` and `--sbom-scanner-command`.

## Changes to vendor/

Some dependencies lack support for AIX. What was changed in `vendor/` by hand is
also in `vendor.patch`, which `make vendor` applies again. See `vendor.sh`, and
run `hack/aix/vendor.sh update` after changing such files.
