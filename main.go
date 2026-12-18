// Command rollouts-plugin-trafficrouter-alb-rule is an Argo Rollouts traffic
// router plugin that sets the weights of existing Application Load Balancer
// listener rules. The Rollouts controller starts it and talks to it over
// go-plugin's RPC; it is not run by hand.
package main

import (
	"context"
	"log"

	"github.com/aws/aws-sdk-go-v2/config"
	elbv2 "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	goplugin "github.com/hashicorp/go-plugin"

	"github.com/argoproj/argo-rollouts/rollout/trafficrouting/plugin/rpc"

	"github.com/splable-oss/rollouts-plugin-trafficrouter-alb-rule/albrule"
)

// handshake is what the Rollouts controller expects of a traffic router.
var handshake = goplugin.HandshakeConfig{
	ProtocolVersion:  1,
	MagicCookieKey:   "ARGO_ROLLOUTS_RPC_PLUGIN",
	MagicCookieValue: "trafficrouter",
}

func main() {
	log.SetFlags(0)
	impl := &albrule.Plugin{
		// The controller's own credentials and region: IRSA, EKS Pod
		// Identity or anything else the default chain reads.
		NewELB: func(ctx context.Context) (albrule.ELB, error) {
			cfg, err := config.LoadDefaultConfig(ctx)
			if err != nil {
				return nil, err
			}
			return elbv2.NewFromConfig(cfg), nil
		},
	}
	goplugin.Serve(&goplugin.ServeConfig{
		HandshakeConfig: handshake,
		Plugins: map[string]goplugin.Plugin{
			"RpcTrafficRouterPlugin": &rpc.RpcTrafficRouterPlugin{Impl: impl},
		},
	})
}
