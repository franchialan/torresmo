package network

// RelayImage serves services whose port differs from the target port.
const RelayImage = ForwarderImage

// LabelServiceRelay marks a service's relay container; its value is the service name.
const LabelServiceRelay = "torresmo.dev/service-relay"

// EndpointsName is the name of a service's backing pods when a relay owns the
// service names: the relay forwards to it, and clients never use it.
func EndpointsName(service, namespace string) string {
	return service + "." + namespace + ".endpoints"
}

// RelayContainerName is the container serving a service's remapped ports.
// "." cannot appear in pod names, so it never clashes with a pod container.
func RelayContainerName(clusterName, namespace, service string) string {
	return "torresmo-" + clusterName + "_" + namespace + "_" + service + ".svc"
}

// relayScript starts one socat per "port=host:targetPort" argument. socat
// resolves the host for every connection, so replicas share the load.
const relayScript = `for s in "$@"; do socat TCP-LISTEN:${s%%=*},fork,reuseaddr TCP:${s#*=} & done; wait`

// RelayEntrypoint runs relayScript; the forwarding specs are passed as the command.
func RelayEntrypoint() []string {
	return []string{"sh", "-c", relayScript, "sh"}
}
