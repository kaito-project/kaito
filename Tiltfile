# Based on https://github.com/tilt-dev/tilt-extensions/blob/master/kubebuilder/Tiltfile

load('ext://restart_process', 'docker_build_with_restart')

settings = {}

tilt_settings = "./tilt-settings.yaml" if os.path.exists("./tilt-settings.yaml") else "./tilt-settings.json"
settings.update(read_yaml(tilt_settings, default = {}))

if 'allowed_contexts' in settings:
    allow_k8s_contexts(settings['allowed_contexts'])
if 'default_registry' in settings:
    # Set the default registry for tilt to use
    default_registry(settings['default_registry'].removesuffix('/'))
if 'feature_gates' in settings:
    # Set the feature gates for the controller
    feature_gates = settings['feature_gates']
else:
    feature_gates = {
        'gatewayAPIInferenceExtension': True,
        'disableNodeAutoProvisioning': False,
    }

def main(IMG='controller:latest', DISABLE_SECURITY_CONTEXT=True):

    DOCKERFILE = '''
    FROM --platform=linux/amd64 mcr.microsoft.com/oss/go/microsoft/golang:1.24
    WORKDIR /
    COPY ./tilt_bin/manager /
    CMD ["/manager"]
    '''

    def yaml():
        cluster_name = k8s_context() if not settings.get('cluster_name') else settings['cluster_name']
        node_provisioner = 'byo' if feature_gates.get('disableNodeAutoProvisioning', False) else 'azure-gpu-provisioner'
        preset_registry = settings.get('preset_registry_name', 'mcr.microsoft.com/aks/kaito').removesuffix('/')
        # Default to the base images that main publishes for the current build inputs.
        base_image_registry = settings.get('base_image_registry', 'ghcr.io/kaito-project/kaito').removesuffix('/')
        base_image_tag = settings.get('base_image_tag', '') or str(local('hack/base-image-hash.sh base', quiet=True)).strip()
        base_cpu_image_tag = settings.get('base_cpu_image_tag', '') or str(local('hack/base-image-hash.sh base-cpu', quiet=True)).strip()

        gfd_settings = settings.get('gpu_feature_discovery', {})
        gfd_flags = ''
        if 'enabled' in gfd_settings.get('nfd', {}):
            gfd_flags += ' --set gpu-feature-discovery.nfd.enabled={}'.format(str(gfd_settings['nfd']['enabled']).lower())
        if 'enabled' in gfd_settings.get('gfd', {}):
            gfd_flags += ' --set gpu-feature-discovery.gfd.enabled={}'.format(str(gfd_settings['gfd']['enabled']).lower())

        helm_template = 'helm template kaito-workspace ./charts/kaito/workspace --namespace kaito-workspace --set clusterName={} --set image.repository=controller --set image.tag=latest --set enableBaseImageAutoUpgrade={} --set featureGates.gatewayAPIInferenceExtension={} --set featureGates.disableNodeAutoProvisioning={} --set featureGates.enableInferenceSetController={} --set featureGates.enableMIG={} --set nodeProvisioner={} --set presetRegistryName={} --set baseImageRegistry={} --set baseImageTag={} --set baseCPUImageTag={}'.format(cluster_name, feature_gates.get('enableBaseImageAutoUpgrade', False), feature_gates['gatewayAPIInferenceExtension'], feature_gates['disableNodeAutoProvisioning'], feature_gates.get('enableInferenceSetController', False), feature_gates.get('enableMIG', False), node_provisioner, preset_registry, base_image_registry, base_image_tag, base_cpu_image_tag) + gfd_flags
        # Set the image name and tag to controller:latest for Tilt to
        # substitute later during docker_build_with_restart
        data = local(helm_template, quiet=True)
        # Tilt's live update conflicts with SecurityContext, until a better solution, just remove it
        if DISABLE_SECURITY_CONTEXT:
            decoded = decode_yaml_stream(data)
            if decoded:
                for d in decoded:
                    # Workaround: Force the namespace to "kaito-workspace" because `helm template` does not correctly render
                    # the subchart namespace. See: https://github.com/fluxcd-community/helm-charts/issues/239.
                    if "namespace" not in d["metadata"]:
                        d["metadata"]["namespace"] = "kaito-workspace"
                    if d["kind"] == "Deployment":
                        if "securityContext" in d['spec']['template']['spec']:
                            d['spec']['template']['spec'].pop('securityContext')
                        for c in d['spec']['template']['spec']['containers']:
                            if "securityContext" in c:
                                c.pop('securityContext')
            return encode_yaml_stream(decoded)
        return data

    def make_manifests():
        return 'make manifests'

    def make_generate():
        return 'make generate'

    def create_namespace(name):
        return 'kubectl create namespace {} || true'.format(name)

    def manager():
        return 'CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o tilt_bin/manager cmd/workspace/*.go'

    # Create the namespace if it doesn't exist
    local(create_namespace('kaito-workspace'), quiet=True)

    # Generate the CRD manifests and kubectl apply them. Re-generate if anything in deps changes.
    local_resource(
        'crd',
        make_generate() + ' && ' + make_manifests() + ' && kubectl apply --server-side -f charts/kaito/workspace/crds --force-conflicts',
        deps=['api'],
        ignore=['*/*/zz_generated.deepcopy.go'],
        labels='Workspace',
    )

    # Deploy the rendered helm chart
    k8s_yaml(yaml())

    # Labels resources from kaito-workspace
    k8s_resource(
        workload='kaito-workspace',
        new_name='deployment',
        labels='Workspace',
        objects=['kaito-workspace-sa:serviceaccount',
                 'kaito-workspace-role:role',
                 'kaito-workspace-clusterrole:clusterrole',
                 'kaito-workspace-rolebinding:rolebinding',
                 'kaito-workspace-rolebinding:clusterrolebinding',
                 'inference-params-template:configmap',
                 'lora-params-template:configmap',
                 'qlora-params-template:configmap',
                 'workspace-webhook-cert:secret',
                 'validation.workspace.kaito.sh:validatingwebhookconfiguration',
        ],
    )
    k8s_resource(
        workload='nvidia-device-plugin-daemonset',
        new_name='device plugin',
        labels='Dependencies',
    )

    # Re-compile the manager binary when anything in deps changes.
    local_resource(
        'manager',
        manager(),
        deps=['api', 'cmd', 'pkg', 'presets'],
        ignore=['*/*/zz_generated.deepcopy.go'],
        labels='Workspace',
    )

    # Build the initial controller image. When a newer manager binary is built,
    # Tilt will replace the old one in the running container with the new one.
    node_provisioner = 'byo' if feature_gates.get('disableNodeAutoProvisioning', False) else 'azure-gpu-provisioner'
    docker_build_with_restart(IMG, '.',
     dockerfile_contents=DOCKERFILE,
     entrypoint='/manager --feature-gates={} --node-provisioner={}'.format(
        ','.join(['{}={}'.format(k, str(v).lower()) for k, v in feature_gates.items()]),
        node_provisioner
     ),
     only=['./tilt_bin/manager'],
     live_update=[
           sync('./tilt_bin/manager', '/manager'),
       ]
    )

main()
