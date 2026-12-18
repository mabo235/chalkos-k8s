# Ceph CSI and Rook: the rbd, ceph and nbd modules load at boot, so ceph-csi, which checks
# /sys/module before it runs modprobe, finds them loaded, and LVM stays for Rook's OSDs on
# encrypted or metadata devices.
{
  config,
  lib,
  pkgs,
  ...
}:
{
  options.chalkos.k8s.ceph.enable = lib.mkOption {
    type = lib.types.bool;
    default = true;
    description = "Whether the image carries what Ceph CSI and Rook need of the host: the `rbd`, `ceph` and `nbd` kernel modules, loaded at boot, and LVM for Rook's OSDs.";
  };

  config = lib.mkIf config.chalkos.k8s.ceph.enable {
    boot.kernelModules = [
      "rbd"
      "ceph"
      "nbd"
    ];
    services.lvm.enable = true;

    # ceph-volume runs LVM through nsenter. The host's system profile is
    # outside the container's search path, even with LVM enabled.
    chalkos.k8s.hostTools = lib.genAttrs [
      "pvchange"
      "pvcreate"
      "pvremove"
      "pvs"
      "pvscan"
      "vgcreate"
      "vgextend"
      "vgreduce"
      "vgremove"
      "vgs"
      "lvchange"
      "lvcreate"
      "lvremove"
      "lvs"
    ] (name: "${lib.getBin pkgs.lvm2}/bin/${name}");
  };
}
