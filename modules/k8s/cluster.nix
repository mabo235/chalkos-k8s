# The cluster the node belongs to, as the units of the flavor read it: the output k8s-cluster
# renders cluster.json, the cluster its Node, Cluster and Flannel documents give on the image, and
# node.json, the node's Kubernetes settings from its Node, Host, Network and Volume documents.
# A document that gives no cluster, or settings the kubelet would not start with, fails the render,
# so the node refuses the delivery. The files are below /run/chalkos/outputs/k8s-cluster,
# where chalkos-k8s's units find them.
{
  chalkos-k8s,
  chalkosLib,
  config,
  lib,
  ...
}:
let
  facts = config.environment.etc."chalkos/flavor-facts.json".source;
in
{
  chalkos.outputs.k8s-cluster = {
    inputs = [
      "Node"
      "Cluster"
    ] ++ lib.optional (config.chalkos.k8s.cni.provider == "flannel") "Flannel" ++ [
      "Endpoint"
      "Host"
      "Network"
      "Volume"
    ];
    render = [
      "${chalkos-k8s}/bin/chalkos-k8s"
      "render"
      "cluster"
      "${facts}"
    ];
    check = chalkosLib.check.run [
      "${chalkos-k8s}/bin/chalkos-k8s"
      "check"
      "cluster"
      "$OUT"
    ];
  };
}
