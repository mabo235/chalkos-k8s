# The flavor's part of the orchestration descriptor. A control plane, a Node of type controlplane,
# coordinates the cluster: it receives every material with its key, as secrets.nix shares them.
#
# Bring-up: chalkctl config apply of a cluster the secrets file does not record as initialized
# gives the first control plane by name its materials and runs bootstrap there, which initialises
# etcd and starts the control plane and answers once the node serves its cluster as the cluster's
# health expects; the etcd cluster's ID it answers is recorded as the cluster's. The other nodes
# then get their materials, the control planes one at a time, each once the one before became an
# etcd voter with its Node Ready and its control-plane pods current, as etcd adds one learner at a
# time, and the workers five at a time, each joined once its Node is Ready. The join names no endpoints for chalkctl to check first: a
# joining node's agent waits for the API server itself, and chalkctl need not reach the API's
# address, which a lab's host or an operator behind NAT does not.
#
# Rollout: upgrades, reboots and deliveries take the control planes first, one at a time, while
# their image or an input to k8s-prepare changes. Both paths protect etcd's quorum and hand
# leadership and VIPs away. Only a reboot drains and uncordons the node. A change of API server
# version runs in stages, with cluster health checked between waves.
{
  chalkosLib,
  config,
  lib,
  ...
}:
let
  inherit (chalkosLib) cel on;
  inherit (config.chalkos) hooks;
  # The control planes that answer for etcd and the API server: those that are etcd members.
  member = "role.coordinator && node.status.k8s.etcd.member";
  anyControlPlane = on.anyOf (cel member);
  anyOtherControlPlane = on.anyOf (cel "${member} && node.name != target.name");
  # Preparing a control plane replaces certificates and can restart every static pod
  # even when an image changes only by digest.
  inputs = builtins.toJSON config.chalkos.outputs.k8s-cluster.inputs;
  restart = "role.coordinator && role.member && change.k8s.prepare";
  # The cluster's health degraded by the target alone: its etcd member, API server or Node.
  targetOnly = ''
    facts.etcd.voters.filter(v, !v.healthy).all(v, v.name == target.name) &&
    facts.apiServers.filter(a, !a.ready).all(a, a.node == target.name) &&
    facts.nodes.filter(n, !n.ready).all(n, n.name == target.name)'';
  voters = "cluster.nodes.filter(n, n.status.k8s.etcd.voter).size()";
  # The specs of the documents of a kind on the nodes that hold one.
  specs =
    kind:
    ''cluster.nodes.filter(n, n.desired.config.documents.exists(d, d.kind == "${kind}")).map(n, n.desired.config.documents.filter(d, d.kind == "${kind}")[0].spec)'';
  sameOnEveryNode = kind: {
    name = "same-${lib.toLower kind}";
    rule = cel "cel.bind(specs, ${specs kind}, specs.all(s, s == specs[0]))";
    message = cel ''"the nodes' ${kind} documents differ; every node of a cluster holds the same ${kind} spec"'';
  };
  oncePerNode = kind: {
    name = "one-${lib.toLower kind}";
    rule = cel ''cluster.nodes.all(n, n.desired.config.documents.filter(d, d.kind == "${kind}").size() <= 1)'';
    message = cel ''"a node holds more than one ${kind} document"'';
  };
in
{
  chalkos.orchestration = {
    facts = hooks.facts;
    plan = hooks.plan;
    status.hook = hooks.status;
    roles = {
      coordinator = cel ''node.config.documents.exists(d, d.kind == "Node" && d.spec.type == "controlplane")'';
      member = cel ''node.status.k8s.phase in ["bootstrapped", "joined"]'';
      vipHolder = cel "node.status.k8s.vip.holder";
    };
    holdNote = "cordoned";
    messages.noCoordinator = "%s is drained through a control plane, but the cluster has none to ask; pass --file, or give a control plane's address with --address";
    changes.prepare = cel "change.documents.exists(d, d.kind in ${inputs})";
    order = [
      {
        select = cel "role.coordinator";
        maxParallel = 1;
        when = cel "change.image || change.k8s.prepare";
      }
      { select = cel "true"; }
    ];
    health = {
      node = [ hooks.node-health ];
      cluster = [
        (hooks.etcd-health.on anyControlPlane { })
        (hooks.api-servers.on anyControlPlane { })
      ];
      expect = cel ''
        facts.etcd.voters.all(v, v.healthy) && facts.etcd.learners.size() == 0 && facts.etcd.leader != "" &&
        facts.apiServers.all(a, a.ready) && facts.nodes.all(n, n.ready)'';
      settle = "1m";
      tolerate.maxUnhealthyNodes = 0;
    };
    phases = {
      beforeReboot = {
        gates = [
          (hooks.etcd-quorum.on anyOtherControlPlane {
            when = cel "role.coordinator";
            args = {
              node = cel "target.name";
              reboot = true;
            };
            disruptive = {
              when = cel "target.status.k8s.etcd.voter && ${voters} < 3";
              reason = cel ''"etcd loses its quorum while " + target.name + " reboots, and the cluster's API is down meanwhile"'';
            };
          })
        ];
        actions = [
          # The reboot restarts the node's etcd member: it holds etcd's restart reservation until
          # it is back, so no renewal or other reboot restarts another member meanwhile. The hook
          # reserves nothing for a node that is no member, or with fewer than three voters.
          (hooks.etcd-restart-reserve.on anyControlPlane {
            when = cel "role.coordinator";
            args.node = cel "target.name";
          })
          (hooks.etcd-move-leader.on anyOtherControlPlane {
            # A single voter has no one to hand its leadership to.
            when = cel "role.coordinator && target.status.k8s.etcd.leader && ${voters} > 1";
            args = {
              away = cel "target.name";
              leader = "";
            };
          })
          (hooks.drain.on anyControlPlane {
            when = cel "role.member";
            args = {
              node = cel "target.name";
              deleteEmptyDir = cel "flags.deleteEmptyDir";
            };
          })
          # Another control plane takes the VIPs over while the node's API server still answers;
          # otherwise they stay on it until its shutdown stops the API server and its lease expires.
          (hooks.vip-release.on on.target { when = cel "role.vipHolder"; })
        ];
        timeout = "1m";
        onTimeout = "fail";
        expectDegraded = {
          when = cel targetOnly;
          for = "15m";
        };
      };
      ready.gates = [ (hooks.node-ready.on on.target { when = cel "role.member"; }) ];
      afterReboot.actions = [
        (hooks.uncordon.on anyControlPlane {
          when = cel "role.member";
          completion = true;
          args.node = cel "target.name";
        })
        # Once the node's etcd member is a healthy voter again, and no renewal of the node's
        # certificates has a restart of the member ahead; also when the run stops or fails before
        # the reboot. A node that never comes back keeps it until its lease expires.
        (hooks.etcd-restart-release.on anyControlPlane {
          when = cel "role.coordinator";
          completion = true;
          args.node = cel "target.name";
        })
      ];
      beforeDelivery = {
        gates = [
          (hooks.etcd-quorum.on anyOtherControlPlane {
            when = cel restart;
            args = {
              node = cel "target.name";
              reboot = true;
            };
            disruptive = {
              when = cel "target.status.k8s.etcd.voter && ${voters} < 3";
              reason = cel ''"etcd may restart on " + target.name + " with fewer than three control planes"'';
            };
          })
        ];
        actions = [
          (hooks.etcd-restart-reserve.on anyControlPlane {
            when = cel restart;
            args.node = cel "target.name";
          })
          (hooks.etcd-move-leader.on anyOtherControlPlane {
            when = cel "${restart} && target.status.k8s.etcd.leader && ${voters} > 1";
            args = {
              away = cel "target.name";
              leader = "";
            };
          })
          # A lone voter cannot hand off the VIP. Releasing it suppresses its own candidacy.
          (hooks.vip-release.on on.target { when = cel "${restart} && role.vipHolder && ${voters} > 1"; })
        ];
        timeout = "1m";
        onTimeout = "fail";
        expectDegraded = {
          when = cel targetOnly;
          for = "15m";
        };
      };
      # chalkctl node remove: a node is drained through another control plane, and a control
      # plane leaves etcd, before its name is retired.
      remove.actions = [
        (hooks.drain.on (on.anyOf (cel "role.coordinator && node.name != target.name")) {
          args = {
            node = cel "target.name";
            deleteEmptyDir = true;
          };
        })
        (hooks.etcd-leave.on on.target {
          when = cel "role.coordinator";
          done = [ "LEFT_ETCD" ];
          args = {
            throughOthers = false;
            leader = "";
          };
        })
      ];
      # A retired name is refused by the API server's admission policy and its Node deleted, on a
      # control plane; a cutoff needs nothing from Kubernetes.
      revoke.actions = [
        (hooks.revoke.on (on.anyOf (cel "role.coordinator")) {
          when = cel "entry.retired";
          args = {
            node = cel "entry.name";
            retired = cel "entry.retired";
          };
        })
      ];
      delivered = {
        gates = [ (hooks.components-current.on on.target { }) ];
        # A delivered action runs after confirmation. The new documents are
        # current by now, so the change that acquired the lease may be empty.
        actions = [
          (hooks.etcd-restart-release.on anyControlPlane {
            when = cel "role.coordinator && role.member";
            args.node = cel "target.name";
          })
        ];
        expectDegraded = {
          when = cel targetOnly;
          for = "5m";
        };
      };
    };
    flags = {
      deleteEmptyDir = {
        type = "bool";
        default = false;
        help = "evict pods with emptyDir volumes too, deleting their data";
      };
      # The plan hook reads it from its arguments' flags.
      allowDowngrade = {
        type = "bool";
        default = false;
        help = "deliver an API server one minor older than the newest the control planes run, to undo an upgrade that some control planes have not reached";
      };
    };
    consistency = [
      (sameOnEveryNode "Cluster")
    ] ++ lib.optional (config.chalkos.k8s.cni.provider == "flannel") (sameOnEveryNode "Flannel") ++ [
      (oncePerNode "Cluster")
    ] ++ lib.optional (config.chalkos.k8s.cni.provider == "flannel") (oncePerNode "Flannel");
    status.columns = [
      {
        name = "APISERVER";
        value = cel "node.status.k8s.versions.apiServer";
      }
      {
        name = "KUBELET";
        value = cel "node.status.k8s.versions.kubelet";
      }
    ];
    bootstrap = {
      select = cel "role.coordinator";
      actions = [ (hooks.bootstrap.on on.target { }) ];
      clusterId = cel "steps.bootstrap.facts.clusterId";
      clusterIdOf = cel "node.status.k8s.etcd.clusterId";
    };
    join = {
      order = [
        {
          select = cel "role.coordinator";
          maxParallel = 1;
        }
        {
          select = cel "!role.coordinator";
          maxParallel = 5;
        }
      ];
      # A node counts as joined once it serves its cluster as the cluster's health expects: its Node
      # Ready and, on a control plane, an etcd voter whose control-plane pods are current and Ready.
      joined = cel ''
        node.status.k8s.nodeReady == "True" &&
          (!role.coordinator || node.status.k8s.etcd.voter && node.status.k8s.controlPlanePodsCurrent)'';
      countsForQuorum = cel "node.status.k8s.etcd.voter";
    };
  };
  # The scenarios under sim run through the descriptor and hook table in virtual time.
  chalkos.tests.bring-up = chalkosLib.simulation { scenarios = ./sim; };
}
