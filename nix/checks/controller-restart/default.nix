# A controller restart on a real systemd: the VMs' transient units, taps,
# sockets and GC roots are real, the controller is the real one, and a deploy
# is a real switch-to-configuration. Only the two ends are fakes: the guest
# (fake-hypervisor.py talks the control channel in place of cloud-hypervisor,
# so the test needs no nested KVM) and GitHub (fake-github.py).
{
  pkgs,
  flake,
  ...
}:
let
  certs = pkgs.runCommand "fake-github-certs" { nativeBuildInputs = [ pkgs.openssl ]; } ''
    mkdir $out
    openssl req -x509 -newkey rsa:2048 -nodes -days 36500 -subj "/CN=fake GitHub CA" \
      -keyout ca.key -out $out/ca.pem
    openssl req -newkey rsa:2048 -nodes -subj "/CN=api.github.com" \
      -keyout $out/key.pem -out server.csr
    openssl x509 -req -in server.csr -CA $out/ca.pem -CAkey ca.key -CAcreateserial -days 36500 \
      -extfile <(echo "subjectAltName=DNS:api.github.com") -out $out/cert.pem
    openssl genrsa -out $out/app-key.pem 2048
  '';
  fake =
    name: file:
    pkgs.writers.writePython3Bin name { flakeIgnore = [ "E501" ]; } (builtins.readFile file)
    // {
      meta.mainProgram = name;
    };
in
pkgs.testers.runNixOSTest {
  name = "controller-restart";

  # The guest manifest names the hypervisor by path, so replacing the packages
  # is all it takes to run the fakes.
  node.pkgs = pkgs.lib.mkForce (
    pkgs.extend (
      _: _: {
        cloud-hypervisor = fake "cloud-hypervisor" ./fake-hypervisor.py;
        virtiofsd = fake "virtiofsd" ./fake-virtiofsd.py;
      }
    )
  );

  nodes.host =
    { pkgs, ... }:
    {
      imports = [ flake.nixosModules.default ];

      # Admission counts 3 GiB per VM against the host's memory; the fake VMs
      # use none of it.
      virtualisation.memorySize = 16384;
      virtualisation.cores = 4;
      system.switch.enable = true;

      networking.hosts."127.0.0.1" = [ "api.github.com" ];
      security.pki.certificateFiles = [ "${certs}/ca.pem" ];
      systemd.services.fake-github = {
        wantedBy = [ "multi-user.target" ];
        before = [ "microvm-scaleset.service" ];
        serviceConfig.ExecStart = "${pkgs.python3.interpreter} ${./fake-github.py} ${certs}/cert.pem ${certs}/key.pem";
      };

      services.microvm-github-runners = {
        enable = true;
        name = "ci";
        urls = [ "https://github.com/test-org" ];
        githubApp = {
          id = "1";
          privateKeyFile = "${certs}/app-key.pem";
        };
        network.externalInterface = "eth1";
      };

      # The deploy under test: only the guest image changes.
      specialisation.new-guest.configuration.services.microvm-github-runners.guestModules = [
        { environment.etc."guest-changed".text = ""; }
      ];
    };

  testScript = ''
    import json

    work = "/var/lib/microvm-scaleset"
    roots = "/nix/var/nix/gcroots/microvm-scaleset-vms"


    def assign(jobs):
        host.succeed(f"echo {jobs} > /run/fake-github/assigned")


    def unit(octet):
        return f"ghr-ci-{octet}.service"


    def show(name, prop):
        return host.succeed(f"systemctl show --property={prop} --value {name}").strip()


    def invocation(octet):
        assert show(unit(octet), "ActiveState") == "active", f"{unit(octet)} is not active"
        return show(unit(octet), "InvocationID")


    def boot(octet):
        """Waits for the VM at an address and returns its runner."""
        host.wait_until_succeeds(f"systemctl is-active {unit(octet)}")
        return host.succeed(f"cd {work} && ls -d ci-{octet}-????????").strip()


    def jitconfig(runner):
        host.wait_until_succeeds(f"test -e {work}/{runner}/jitconfig")
        return host.succeed(f"cat {work}/{runner}/jitconfig")


    def reports_reach_controller(runner):
        seen = int(host.succeed(f"cat {work}/{runner}/stats"))
        host.wait_until_succeeds(f"test $(cat {work}/{runner}/stats) -gt {seen + 2}")


    def controller():
        """The controller's PID and the guest manifest it runs with."""
        pid = show("microvm-scaleset", "MainPID")
        manifest = host.succeed(
            f"tr '\\0' '\\n' </proc/{pid}/cmdline | sed -n 's/^--guest-manifest=//p'"
        ).strip()
        return pid, manifest


    def guest_cmdline(runner):
        args = json.loads(host.succeed(f"cat {work}/{runner}/argv.json"))
        return args[args.index("--cmdline") + 1]


    def adopted(runner):
        host.wait_until_succeeds(
            f"journalctl -b -u microvm-scaleset | grep 'adopted running VM' | grep -q 'runner={runner} '"
        )


    host.wait_for_unit("fake-github.service")
    # The specialisation has no specialisation of its own, so its path is
    # read before the first switch.
    new_guest = host.succeed("readlink -f /run/current-system/specialisation/new-guest").strip()
    switch = f"{new_guest}/bin/switch-to-configuration test"
    host.wait_until_succeeds(
        "journalctl -b -u microvm-scaleset | grep -q 'cloud-hypervisor pool ready'"
    )

    with subtest("a job gets a VM"):
        assign(1)
        first = boot(10)
        assert jitconfig(first) == f"jit-for-{first}"
        reports_reach_controller(first)
        old_pid, old_manifest = controller()
        first_invocation = invocation(10)
        assert host.succeed(f"readlink {roots}/{first}").strip() == old_manifest

    with subtest("a deploy of a changed guest restarts the controller and keeps the VM"):
        host.succeed(switch)
        adopted(first)
        new_pid, new_manifest = controller()
        assert new_pid != old_pid, "the controller was not restarted"
        assert new_manifest != old_manifest, "the controller did not take the new guest"
        assert invocation(10) == first_invocation, "the VM was restarted"
        reports_reach_controller(first)

    with subtest("the next VM boots from the new guest while the old VM runs"):
        assign(2)
        second = boot(11)
        assert jitconfig(second) == f"jit-for-{second}"
        old_cmdline = json.loads(host.succeed(f"cat {old_manifest}"))["cmdline"]
        new_cmdline = json.loads(host.succeed(f"cat {new_manifest}"))["cmdline"]
        assert old_cmdline != new_cmdline
        assert guest_cmdline(first).startswith(old_cmdline + " ")
        assert guest_cmdline(second).startswith(new_cmdline + " ")
        assert host.succeed(f"readlink {roots}/{first}").strip() == old_manifest
        assert host.succeed(f"readlink {roots}/{second}").strip() == new_manifest
        assert invocation(10) == first_invocation

    with subtest("the old job ends and only its VM goes"):
        second_invocation = invocation(11)
        host.succeed(f"touch {work}/{first}/stop")
        host.wait_until_fails(f"test -e {work}/{first}.record.json")
        assign(1)
        host.fail(f"test -e {work}/{first} -o -e {work}/{first}.json -o -L {roots}/{first}")
        host.wait_until_succeeds(f"grep -qx {first} /run/fake-github/removed")
        assert invocation(11) == second_invocation

    with subtest("a VM that waits for its JIT config outlives a killed controller"):
        host.succeed("mkdir -p /run/fake-hypervisor && touch /run/fake-hypervisor/hold-jit")
        assign(2)
        third = boot(10)
        third_invocation = invocation(10)
        host.succeed("systemctl kill --signal=KILL microvm-scaleset.service")
        adopted(third)
        adopted(second)
        host.succeed("rm /run/fake-hypervisor/hold-jit")
        assert jitconfig(third) == f"jit-for-{third}"
        reports_reach_controller(second)
        assert invocation(10) == third_invocation
        assert invocation(11) == second_invocation
        # Both jobs have their VM; the restart made no third one.
        host.sleep(15)
        host.fail(f"ls -d {work}/ci-12-*")
        host.fail(f"grep -qx -e {second} -e {third} /run/fake-github/removed")

    with subtest("a deploy that changes nothing leaves the controller alone"):
        pid, _ = controller()
        host.succeed(switch)
        assert controller()[0] == pid
  '';
}
