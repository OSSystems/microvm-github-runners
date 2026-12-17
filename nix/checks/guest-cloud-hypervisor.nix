{
  pkgs,
  flake,
  system,
  ...
}:
let
  inherit (pkgs) lib;
  inherit (flake.lib) hostConfig;
  ch = hostConfig system "cloud-hypervisor" { };
  chOtherGuest = hostConfig system "cloud-hypervisor" {
    guestModules = [ { environment.etc."guest-changed".text = ""; } ];
  };
  controller = c: c.systemd.services.microvm-scaleset;
  qemu = hostConfig system "qemu" { poolSize = 2; };
  guest = ch.services.microvm-github-runners.guestConfig;
  cfg = guest.microvm-github-runner;
  params = guest.microvm.kernelParams;
  param = name: lib.findFirst (p: lib.hasPrefix "${name}=" p) null params;
  movableRatio = param "memory_hotplug.auto_movable_ratio";
  services = guest.systemd.services;
  requests = cfg.controlRequests;
  boundedOnlyAfterSending =
    request:
    !lib.any (lib.hasPrefix "-T") request.args
    && lib.any (
      i:
      lib.elemAt request.args i == "-t" && lib.elemAt request.args (i + 1) == toString request.timeoutSec
    ) (lib.range 0 (lib.length request.args - 2));
  tmp = guest.fileSystems."/tmp" or null;
  failures = lib.filter (c: !c.ok) [
    {
      ok =
        movableRatio != null
        &&
          lib.toInt (lib.removePrefix "memory_hotplug.auto_movable_ratio=" movableRatio) * cfg.bootMemMiB
          >= 100 * (cfg.maxMemMiB - cfg.bootMemMiB);
      msg = "auto_movable_ratio must let ZONE_MOVABLE take all hotpluggable memory, got ${toString movableRatio}";
    }
    {
      ok = param "memory_hotplug.memmap_on_memory" == "memory_hotplug.memmap_on_memory=1";
      msg = "hotplugged memory must carry its own memmap";
    }
    {
      ok = boundedOnlyAfterSending requests.jitconfig && boundedOnlyAfterSending requests.stats;
      msg = "control requests must be bounded by -t alone";
    }
    {
      ok =
        services.runner-jitconfig.serviceConfig.TimeoutStartSec or 0
        >= requests.jitconfig.timeoutSec * requests.jitconfig.attempts;
      msg = "runner-jitconfig must outlast every attempt of its request";
    }
    {
      ok =
        lib.toList (ch.systemd.services.microvm-scaleset.serviceConfig.ExecStartPre or [ ]) == [
          "${pkgs.coreutils}/bin/ln -sfn ${ch.services.microvm-github-runners.guestManifest} /nix/var/nix/gcroots/microvm-scaleset-guest"
        ];
      msg = "the guest manifest the controller starts with must be a GC root";
    }
    {
      ok = (controller ch).restartIfChanged && !(controller ch).reloadIfChanged;
      msg = "a deploy that changes microvm-scaleset must restart it, so it adopts the running VMs under the new configuration";
    }
    {
      ok = !(controller ch).stopIfChanged;
      msg = "microvm-scaleset must not stay down during the activation of a deploy";
    }
    {
      ok = lib.elem "runner-jitconfig.service" (services.runner-stats.after or [ ]);
      msg = "a guest must report only after it fetched its JIT config; the controller's watchdog takes a report as proof of the fetch";
    }
    {
      ok = (controller ch).serviceConfig.ExecStart != (controller chOtherGuest).serviceConfig.ExecStart;
      msg = "a changed guest image must change the microvm-scaleset unit";
    }
    {
      ok = lib.hasInfix "--gcroot-dir=/nix/var/nix/gcroots/" (controller ch).serviceConfig.ExecStart;
      msg = "every VM must root the guest image it booted from";
    }
    {
      ok =
        tmp != null
        && lib.hasPrefix "/var/" tmp.device
        && lib.elem "bind" tmp.options
        && lib.elem "tmp.mount" (services.runner-tmp.requiredBy or [ ])
        && lib.elem "tmp.mount" (services.runner-tmp.before or [ ]);
      msg = "/tmp must be a bind of a directory on the VM disk, created before it is mounted";
    }
    {
      ok = lib.any (o: builtins.match "size=[0-9]+%" o != null) (
        lib.concatMap (lib.splitString ",") guest.fileSystems."/".options
      );
      msg = "the root tmpfs must stay bounded by a share of the boot memory";
    }
    {
      ok = (services.runner-identity.unitConfig.FailureAction or null) == "poweroff";
      msg = "a VM without identity must power off";
    }
    {
      ok =
        !(ch.systemd.network.networks ? "21-microvm-github-runner-taps")
        && qemu.systemd.network.networks ? "21-microvm-github-runner-taps";
      msg = "only the QEMU backend leaves tap bridging to networkd";
    }
  ];
in
if failures == [ ] then
  pkgs.writeText "guest-cloud-hypervisor-eval" "ok"
else
  throw ("guest-cloud-hypervisor: " + lib.concatMapStringsSep "; " (c: c.msg) failures)
