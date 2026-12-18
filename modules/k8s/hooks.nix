# The flavor's hooks, which chalkos-k8s-hooks serves as thin clients of the agent's socket:
#   - check-delivery, the node's delivery check, which refuses materials of another kind of node
#     than the Node document gives, and a worker's kubelet certificate for another node, and
#     keeps a delivery waiting while the agent adds the node's etcd member;
#   - facts, the node's facts the descriptor reads as node.status.k8s;
#   - node-health, the boot's health check of the node's part in its cluster;
#   - bootstrap, which initialises the cluster on its first control plane;
#   - status, the node's section of chalkctl status and its tab on the console;
#   - etcd-members, etcd-leave, etcd-remove-member, etcd-restart-lock and etcd-restart-unlock,
#     which list the members of the node's etcd cluster, take the node out of it, remove another
#     member, and show and delete etcd's restart reservation, as the operations of operations.nix
#     run them;
#   - plan, etcd-quorum, etcd-health, api-servers, node-ready and components-current, which the
#     rollout reads, and drain, uncordon, etcd-move-leader, etcd-restart-reserve,
#     etcd-restart-release and vip-release, which it runs, as orchestration.nix names them;
#     vip-release asks chalkos-k8s vip's socket;
#   - revoke, which shuts a retired name out of the cluster: the API server's admission policy
#     refuses it and its Node is deleted;
#   - renew-kubelet-serving, restart-addons, reencrypt-secrets and token-secrets, the steps of the
#     rotations of rotations.nix, and pods-trust-ca, tokens-current and encrypted-current, the
#     guards their finishes wait for.
# registry.nix declares the cluster registry's hooks, which ask the registry's socket.
# The hooks run as root without capabilities, which reaches the socket, readable by root alone,
# and hardened's sandbox allows Unix sockets.
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
let
  chalkos-k8s-hooks = pkgs.callPackage ../../nix/packages/chalkos-k8s-hooks.nix { };
  program = [ (lib.getExe chalkos-k8s-hooks) ];
  # With BGP, the status asks FRR for the node's sessions through vtysh, as a member of frrvty, the
  # group of FRR's sockets, while the output k8s-frr holds its speaker marker; the output's
  # directory, below the hidden /run/chalkos, is bound back, and may be missing, as in maintenance
  # mode.
  bgp = config.chalkos.k8s.bgp.enable;
  status = chalkosLib.hook {
    program =
      program
      ++ lib.optionals bgp [
        "-vtysh"
        "${config.chalkos.router.frr.package}/bin/vtysh"
        "-speaker"
        config.chalkos.router.frr.marker
      ];
    role = "reader";
    sandbox =
      chalkosLib.sandbox.hardened
      // lib.optionalAttrs bgp {
        SupplementaryGroups = [ "frrvty" ];
        BindReadOnlyPaths = [ "-${config.chalkos.outputs.k8s-frr.dir}" ];
      };
  };
in
{
  chalkos.hooks = {
    check-delivery = chalkosLib.hook { inherit program; };
    facts = chalkosLib.hook {
      inherit program;
      role = "reader";
    };
    node-health = chalkosLib.hook {
      inherit program;
      role = "reader";
    };
    # It starts a cluster, which the operator who brings it up does.
    bootstrap = chalkosLib.hook {
      inherit program;
      role = "admin";
    };
    inherit status;
    etcd-members = chalkosLib.hook {
      inherit program;
      role = "reader";
    };
    # They change the cluster's etcd, which an admin does.
    etcd-leave = chalkosLib.hook {
      inherit program;
      role = "admin";
    };
    etcd-remove-member = chalkosLib.hook {
      inherit program;
      role = "admin";
    };
    etcd-restart-lock = chalkosLib.hook {
      inherit program;
      role = "reader";
    };
    # It lets restarts of etcd's members go on that a lost node held back.
    etcd-restart-unlock = chalkosLib.hook {
      inherit program;
      role = "admin";
    };
    # It shuts a retired name out of the cluster, which an admin does.
    revoke = chalkosLib.hook {
      inherit program;
      role = "admin";
    };
  }
  //
    lib.genAttrs [ "plan" "etcd-quorum" "etcd-health" "api-servers" "node-ready" "daemonsets-ready" "components-current" ]
      (
        _:
        chalkosLib.hook {
          inherit program;
          role = "reader";
        }
      )
  # The rotations' reads.
  //
    lib.genAttrs
      [
        "token-secrets"
        "pods-trust-ca"
        "tokens-current"
        "encrypted-current"
      ]
      (
        _:
        chalkosLib.hook {
          inherit program;
          role = "reader";
        }
      )
  # The rotations' steps, which change the cluster as an admin does.
  // lib.genAttrs [ "renew-kubelet-serving" "restart-addons" "reencrypt-secrets" ] (
    _:
    chalkosLib.hook {
      inherit program;
      role = "admin";
    }
  )
  # A rollout's steps, which an operator runs.
  //
    lib.genAttrs
      [
        "drain"
        "uncordon"
        "etcd-move-leader"
        "etcd-restart-reserve"
        "etcd-restart-release"
        "vip-release"
      ]
      (
        _:
        chalkosLib.hook {
          inherit program;
          role = "operator";
        }
      );
  chalkos.nodeHooks.deliveryCheck = config.chalkos.hooks.check-delivery;
}
