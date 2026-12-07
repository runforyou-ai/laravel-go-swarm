package deploy

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// RenderTraefik 根据配置渲染 Swarm 边缘 Traefik v3 Stack YAML。
func RenderTraefik(cfg *ResolvedConfig) (string, error) {
	if strings.TrimSpace(cfg.Target.ACMEEmail) == "" {
		return "", fmt.Errorf("target %q: acme_email is required to render Traefik config", cfg.TargetName)
	}

	edge := cfg.App.Edge
	cmd := []string{
		"--providers.swarm=true",
		"--providers.swarm.exposedbydefault=false",
		"--providers.swarm.network=" + edge.Network,
		"--providers.swarm.refreshseconds=" + edge.RefreshSeconds.DurationValue().String(),
		"--entrypoints.web.address=:80",
		"--entrypoints.web.http.redirections.entrypoint.to=websecure",
		"--entrypoints.web.http.redirections.entrypoint.scheme=https",
		"--entrypoints.websecure.address=:443",
		"--entrypoints.websecure.transport.respondingTimeouts.readTimeout=" + edge.ReadTimeout.DurationValue().String(),
		"--entrypoints.websecure.transport.respondingTimeouts.writeTimeout=" + edge.WriteTimeout.DurationValue().String(),
		"--entrypoints.websecure.transport.respondingTimeouts.idleTimeout=" + edge.IdleTimeout.DurationValue().String(),
		"--certificatesresolvers." + edge.CertResolver + ".acme.httpchallenge=true",
		"--certificatesresolvers." + edge.CertResolver + ".acme.httpchallenge.entrypoint=web",
		"--certificatesresolvers." + edge.CertResolver + ".acme.email=" + cfg.Target.ACMEEmail,
		"--certificatesresolvers." + edge.CertResolver + ".acme.storage=/letsencrypt/acme.json",
		"--log.level=INFO",
	}

	doc := map[string]any{
		"services": map[string]any{
			"traefik": map[string]any{
				"image":   edge.Image,
				"command": cmd,
				"ports": []map[string]any{
					{"target": 80, "published": 80, "protocol": "tcp", "mode": "host"},
					{"target": 443, "published": 443, "protocol": "tcp", "mode": "host"},
				},
				"volumes": []string{
					"/var/run/docker.sock:/var/run/docker.sock:ro",
					"traefik_letsencrypt:/letsencrypt",
				},
				"networks": []string{edge.Network},
				"deploy": map[string]any{
					"replicas": 1,
					"placement": map[string]any{
						"constraints": []string{"node.role == manager"},
					},
					"update_config": map[string]any{
						"parallelism":    1,
						"order":          "stop-first",
						"failure_action": "rollback",
					},
					"restart_policy": map[string]any{
						"condition": "on-failure",
					},
				},
			},
		},
		"networks": map[string]any{
			edge.Network: map[string]any{
				"external": true,
			},
		},
		"volumes": map[string]any{
			"traefik_letsencrypt": map[string]any{},
		},
	}

	return marshalYAML(doc)
}

// RenderStack 根据 ResolvedConfig、镜像引用与可选 Secret 名称生成 Docker Swarm Stack YAML。
func RenderStack(cfg *ResolvedConfig, imageRef, secretName string) (string, error) {
	if strings.TrimSpace(imageRef) == "" {
		return "", fmt.Errorf("imageRef is required to render stack")
	}

	serviceNames := cfg.OrderedServiceNames()
	publicServices := cfg.PublicServiceNames()
	edgeNet := cfg.App.Edge.Network

	servicesNode := &yaml.Node{Kind: yaml.MappingNode}
	externalNetworks := map[string]bool{}

	for _, svcName := range serviceNames {
		svc := cfg.App.Services[svcName]
		svcMap := &yaml.Node{Kind: yaml.MappingNode}

		addMapEntry(svcMap, "image", scalarNode(imageRef))
		if len(svc.Command) > 0 {
			addMapEntry(svcMap, "command", stringSeqNode(svc.Command))
		}

		envMap := buildServiceEnv(cfg, svc)
		if len(envMap) > 0 {
			addMapEntry(svcMap, "environment", sortedStringMapNode(envMap))
		}

		if secretName != "" {
			secretItem := &yaml.Node{Kind: yaml.MappingNode}
			addMapEntry(secretItem, "source", scalarNode("app_env"))
			addMapEntry(secretItem, "target", scalarNode(svc.SecretTarget))
			addMapEntry(secretItem, "uid", scalarNode(svc.SecretUID))
			addMapEntry(secretItem, "gid", scalarNode(svc.SecretGID))
			addMapEntry(secretItem, "mode", intNode("0400"))
			addMapEntry(svcMap, "secrets", &yaml.Node{Kind: yaml.SequenceNode, Content: []*yaml.Node{secretItem}})
		}

		networks := mergeUniqueStrings(nil, svc.Networks)
		if svc.IsPublic() {
			networks = mergeUniqueStrings([]string{edgeNet}, networks)
		}
		for _, n := range networks {
			externalNetworks[n] = true
		}
		if len(networks) > 0 {
			addMapEntry(svcMap, "networks", stringSeqNode(networks))
		}
		if len(svc.Volumes) > 0 {
			addMapEntry(svcMap, "volumes", stringSeqNode(svc.Volumes))
		}
		if len(svc.ExtraHosts) > 0 {
			addMapEntry(svcMap, "extra_hosts", stringSeqNode(svc.ExtraHosts))
		}

		addMapEntry(svcMap, "stop_grace_period", scalarNode(svc.StopGracePeriod.DurationValue().String()))
		addMapEntry(svcMap, "healthcheck", buildHealthcheckNode(svc.Healthcheck))
		addMapEntry(svcMap, "deploy", buildDeployNode(cfg, svcName, svc, len(publicServices)))

		addMapEntry(servicesNode, svcName, svcMap)
	}

	root := &yaml.Node{Kind: yaml.MappingNode}
	addMapEntry(root, "services", servicesNode)

	if len(externalNetworks) > 0 {
		netsNode := &yaml.Node{Kind: yaml.MappingNode}
		for _, netName := range slices.Sorted(maps.Keys(externalNetworks)) {
			netCfg := &yaml.Node{Kind: yaml.MappingNode}
			addMapEntry(netCfg, "external", boolNode(true))
			addMapEntry(netsNode, netName, netCfg)
		}
		addMapEntry(root, "networks", netsNode)
	}

	if secretName != "" {
		appEnvNode := &yaml.Node{Kind: yaml.MappingNode}
		addMapEntry(appEnvNode, "external", boolNode(true))
		addMapEntry(appEnvNode, "name", scalarNode(secretName))

		secretsNode := &yaml.Node{Kind: yaml.MappingNode}
		addMapEntry(secretsNode, "app_env", appEnvNode)
		addMapEntry(root, "secrets", secretsNode)
	}

	out, err := yaml.Marshal(root)
	if err != nil {
		return "", fmt.Errorf("marshal stack yaml: %w", err)
	}
	return string(out), nil
}

func buildServiceEnv(cfg *ResolvedConfig, svc ServiceConfig) map[string]string {
	env := map[string]string{}
	if svc.Port > 0 {
		env["SERVER_HOST"] = "0.0.0.0"
		env["SERVER_PORT"] = strconv.Itoa(svc.Port)
	}
	if d := svc.ShutdownTimeout.DurationValue(); d > 0 {
		env["SERVER_SHUTDOWN_TIMEOUT"] = strconv.Itoa(int(d / time.Second))
	}
	if d := svc.DrainDelay.DurationValue(); d > 0 {
		if d%time.Second == 0 {
			env["SHUTDOWN_DRAIN_DELAY"] = strconv.Itoa(int(d / time.Second))
		} else {
			env["SHUTDOWN_DRAIN_DELAY"] = d.String()
		}
	}
	maps.Copy(env, cfg.Target.Env)
	maps.Copy(env, svc.Env)
	return env
}

func buildHealthcheckNode(hc HealthcheckConfig) *yaml.Node {
	node := &yaml.Node{Kind: yaml.MappingNode}
	if hc.Disabled {
		addMapEntry(node, "disable", boolNode(true))
		return node
	}
	addMapEntry(node, "test", stringSeqNode(hc.Command))
	addMapEntry(node, "interval", scalarNode(hc.Interval.DurationValue().String()))
	addMapEntry(node, "timeout", scalarNode(hc.Timeout.DurationValue().String()))
	addMapEntry(node, "retries", intNode(strconv.Itoa(hc.Retries)))
	addMapEntry(node, "start_period", scalarNode(hc.StartPeriod.DurationValue().String()))
	return node
}

func buildDeployNode(cfg *ResolvedConfig, svcName string, svc ServiceConfig, publicCount int) *yaml.Node {
	deployNode := &yaml.Node{Kind: yaml.MappingNode}
	addMapEntry(deployNode, "replicas", intNode(strconv.Itoa(cfg.EffectiveReplicas(svcName))))

	updateCfg := &yaml.Node{Kind: yaml.MappingNode}
	addMapEntry(updateCfg, "parallelism", intNode("1"))
	addMapEntry(updateCfg, "delay", scalarNode("5s"))
	addMapEntry(updateCfg, "order", scalarNode(svc.UpdateOrder))
	addMapEntry(updateCfg, "monitor", scalarNode(svc.Monitor.DurationValue().String()))
	addMapEntry(updateCfg, "failure_action", scalarNode("rollback"))
	addMapEntry(updateCfg, "max_failure_ratio", intNode("0"))
	addMapEntry(deployNode, "update_config", updateCfg)

	rollbackCfg := &yaml.Node{Kind: yaml.MappingNode}
	addMapEntry(rollbackCfg, "parallelism", intNode("1"))
	addMapEntry(rollbackCfg, "order", scalarNode(svc.UpdateOrder))
	addMapEntry(rollbackCfg, "monitor", scalarNode(svc.Monitor.DurationValue().String()))
	addMapEntry(deployNode, "rollback_config", rollbackCfg)

	restartPolicy := &yaml.Node{Kind: yaml.MappingNode}
	addMapEntry(restartPolicy, "condition", scalarNode("on-failure"))
	addMapEntry(restartPolicy, "delay", scalarNode("5s"))
	addMapEntry(deployNode, "restart_policy", restartPolicy)

	labels := buildDeployLabels(cfg, svcName, svc, publicCount)
	if len(labels) > 0 {
		addMapEntry(deployNode, "labels", stringSeqNode(labels))
	}
	return deployNode
}

func buildDeployLabels(cfg *ResolvedConfig, svcName string, svc ServiceConfig, publicCount int) []string {
	var labels []string
	if svc.IsPublic() {
		routerName := cfg.Target.Stack
		if publicCount > 1 {
			routerName = cfg.Target.Stack + "-" + svcName
		}
		domains := mergeUniqueStrings([]string{cfg.Target.Domain}, cfg.Target.ExtraDomains)
		hostExprs := make([]string, 0, len(domains))
		for _, domain := range domains {
			hostExprs = append(hostExprs, fmt.Sprintf("Host(`%s`)", domain))
		}
		rule := strings.Join(hostExprs, " || ")

		labels = append(labels,
			"traefik.enable=true",
			"traefik.swarm.network="+cfg.App.Edge.Network,
			fmt.Sprintf("traefik.http.routers.%s.rule=%s", routerName, rule),
			fmt.Sprintf("traefik.http.routers.%s.entrypoints=websecure", routerName),
			fmt.Sprintf("traefik.http.routers.%s.tls=true", routerName),
			fmt.Sprintf("traefik.http.routers.%s.tls.certresolver=%s", routerName, cfg.App.Edge.CertResolver),
			fmt.Sprintf("traefik.http.services.%s.loadbalancer.server.port=%d", routerName, svc.Port),
		)
		if svc.Streaming {
			labels = append(labels, fmt.Sprintf("traefik.http.services.%s.loadbalancer.responseforwarding.flushinterval=-1", routerName))
		}
		if !svc.Healthcheck.Disabled {
			labels = append(labels,
				fmt.Sprintf("traefik.http.services.%s.loadbalancer.healthcheck.path=%s", routerName, cfg.Target.HealthPath),
				fmt.Sprintf("traefik.http.services.%s.loadbalancer.healthcheck.interval=1s", routerName),
				fmt.Sprintf("traefik.http.services.%s.loadbalancer.healthcheck.timeout=1s", routerName),
			)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(svc.Labels)) {
		labels = append(labels, k+"="+svc.Labels[k])
	}
	return labels
}

func mergeUniqueStrings(base, extra []string) []string {
	seen := make(map[string]bool, len(base)+len(extra))
	var out []string
	for _, s := range append(slices.Clone(base), extra...) {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

func marshalYAML(v any) (string, error) {
	out, err := yaml.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func addMapEntry(mapping *yaml.Node, key string, val *yaml.Node) {
	mapping.Content = append(mapping.Content, scalarNode(key), val)
}

func scalarNode(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
}

func intNode(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: v}
}

func boolNode(v bool) *yaml.Node {
	if v {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"}
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"}
}

func stringSeqNode(items []string) *yaml.Node {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Content: make([]*yaml.Node, 0, len(items))}
	for _, item := range items {
		seq.Content = append(seq.Content, scalarNode(item))
	}
	return seq
}

func sortedStringMapNode(m map[string]string) *yaml.Node {
	mapping := &yaml.Node{Kind: yaml.MappingNode}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		addMapEntry(mapping, k, scalarNode(m[k]))
	}
	return mapping
}
