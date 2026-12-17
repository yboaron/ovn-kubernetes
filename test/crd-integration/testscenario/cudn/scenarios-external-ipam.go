// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package cudn

import "github.com/ovn-kubernetes/ovn-kubernetes/test/crd-integration/testscenario"

// ExternalIPAMInvalid covers the CEL rules that confine ipam.mode External to
// a primary Layer2 ClusterUserDefinedNetwork with a plugin endpoint and
// subnets (OKEP-6831). Each scenario names the specific rule it exercises, so
// a relaxed rule fails here rather than silently admitting a network
// cluster-manager cannot serve.
var ExternalIPAMInvalid = []testscenario.ValidateCRScenario{
	{
		Description: "External ipam.mode requires an externalIPAM section",
		ExpectedErr: `External ipam.mode requires externalIPAM configuration`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: external-no-config-fail
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["10.50.0.0/16"]
      ipam:
        mode: External
`,
	},
	{
		// url is a required field, so the structural check fires before
		// the CEL rule gets a chance; either way the CR is refused.
		Description: "externalIPAM without a url is rejected",
		ExpectedErr: `spec.network.layer2.ipam.externalIPAM.url: Required value`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: external-no-url-fail
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["10.50.0.0/16"]
      ipam:
        mode: External
        externalIPAM:
          name: atlas-prod
`,
	},
	{
		Description: "externalIPAM.url must be http or https",
		ExpectedErr: `spec.network.layer2.ipam.externalIPAM.url`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: external-bad-scheme-fail
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["10.50.0.0/16"]
      ipam:
        mode: External
        externalIPAM:
          name: atlas-prod
          url: "ftp://external-ipam.example.net:9500"
`,
	},
	{
		Description: "externalIPAM is forbidden when ipam.mode is not External",
		ExpectedErr: `externalIPAM must be unset when ipam.mode is not External`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: external-config-enabled-mode-fail
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["10.50.0.0/16"]
      ipam:
        mode: Enabled
        externalIPAM:
          name: atlas-prod
          url: "https://external-ipam.example.net:9500"
`,
	},
	{
		Description: "subnets are required with External ipam.mode",
		ExpectedErr: `Subnets are required when ipam.mode is External`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: external-no-subnets-fail
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer2
    layer2:
      role: Primary
      ipam:
        mode: External
        externalIPAM:
          name: atlas-prod
          url: "https://external-ipam.example.net:9500"
`,
	},
	{
		Description: "External ipam.mode is rejected for a Secondary network",
		ExpectedErr: `External ipam.mode is only supported for Primary network`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: external-secondary-fail
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer2
    layer2:
      role: Secondary
      subnets: ["10.50.0.0/16"]
      ipam:
        mode: External
        externalIPAM:
          name: atlas-prod
          url: "https://external-ipam.example.net:9500"
`,
	},
	{
		Description: "reservedSubnets is rejected with External ipam.mode",
		ExpectedErr: `reservedSubnets is not supported with External ipam.mode`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: external-reserved-subnets-fail
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["10.50.0.0/16"]
      reservedSubnets: ["10.50.1.0/24"]
      ipam:
        mode: External
        externalIPAM:
          name: atlas-prod
          url: "https://external-ipam.example.net:9500"
`,
	},
	{
		Description: "External ipam.mode is rejected on a Localnet network",
		ExpectedErr: `External ipam.mode is only supported for Layer2 topology`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: external-localnet-fail
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Localnet
    localnet:
      role: Secondary
      physicalNetworkName: physnet
      subnets: ["10.50.0.0/16"]
      ipam:
        mode: External
        externalIPAM:
          name: atlas-prod
          url: "https://external-ipam.example.net:9500"
`,
	},
	{
		Description: "timeoutSeconds must be within bounds",
		ExpectedErr: `spec.network.layer2.ipam.externalIPAM.timeoutSeconds`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: external-timeout-too-large-fail
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["10.50.0.0/16"]
      ipam:
        mode: External
        externalIPAM:
          name: atlas-prod
          url: "https://external-ipam.example.net:9500"
          timeoutSeconds: 61
`,
	},
}

// ExternalIPAMUDNInvalid keeps External a cluster-scoped decision. Layer2Config
// is shared between UDN and CUDN, so without this rule a namespace tenant
// could point their own network at a pool shared across clusters.
var ExternalIPAMUDNInvalid = []testscenario.ValidateCRScenario{
	{
		Description: "External ipam.mode is rejected on a namespaced UserDefinedNetwork",
		ExpectedErr: `External ipam.mode is only supported on ClusterUserDefinedNetwork`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: UserDefinedNetwork
metadata:
  name: external-udn-fail
  namespace: default
spec:
  topology: Layer2
  layer2:
    role: Primary
    subnets: ["10.50.0.0/16"]
    ipam:
      mode: External
      externalIPAM:
        name: atlas-prod
        url: "https://external-ipam.example.net:9500"
`,
	},
}

// ExternalIPAMValid is the shape OKEP-6831 targets, including the widened
// Persistent rule: lifecycle Persistent is allowed on External because the
// IPAMClaim reference is what the plugin uses as the allocation owner.
var ExternalIPAMValid = []testscenario.ValidateCRScenario{
	{
		Description: "valid primary Layer2 CUDN with External ipam.mode",
		Name:        "external-primary-layer2",
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: external-primary-layer2
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["10.50.0.0/16"]
      infrastructureSubnets: ["10.50.0.0/28"]
      defaultGatewayIPs: ["10.50.0.1"]
      ipam:
        mode: External
        externalIPAM:
          name: atlas-prod
          url: "https://external-ipam.example.net:9500"
          timeoutSeconds: 5
`,
	},
	{
		Description: "External ipam.mode with Persistent lifecycle",
		Name:        "external-persistent",
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: external-persistent
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["10.50.0.0/16"]
      ipam:
        mode: External
        lifecycle: Persistent
        externalIPAM:
          name: atlas-prod
          url: "https://external-ipam.example.net:9500"
`,
	},
	{
		Description: "External ipam.mode with a plain http endpoint and a caBundle",
		Name:        "external-http-cabundle",
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: external-http-cabundle
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["10.50.0.0/16", "2001:db8::/64"]
      ipam:
        mode: External
        externalIPAM:
          name: atlas-prod
          url: "http://external-ipam.example.net:9500"
          caBundle: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSUIKLS0tLS1FTkQgQ0VSVElGSUNBVEUtLS0tLQo=
`,
	},
	{
		Description: "Enabled ipam.mode is unaffected and still requires no externalIPAM",
		Name:        "enabled-unchanged",
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: enabled-unchanged
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["10.50.0.0/16"]
      ipam:
        mode: Enabled
        lifecycle: Persistent
`,
	},
}
