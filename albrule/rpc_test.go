package albrule

import (
	"context"
	"testing"

	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	goplugin "github.com/hashicorp/go-plugin"

	"github.com/argoproj/argo-rollouts/rollout/trafficrouting/plugin/rpc"
)

// The controller's side of go-plugin reaches the plugin: the Rollout, with
// its configuration, survives the RPC encoding, and the weight is set.
func TestTheControllerCallsThePluginOverRPC(t *testing.T) {
	f := &fakeELB{rules: []elbtypes.Rule{rule("r1", forwardTo(stableARN))}}
	impl := &Plugin{NewELB: func(context.Context) (ELB, error) { return f, nil }}
	client, _ := goplugin.TestPluginRPCConn(t, map[string]goplugin.Plugin{
		"RpcTrafficRouterPlugin": &rpc.RpcTrafficRouterPlugin{Impl: impl},
	}, nil)
	defer func() { _ = client.Close() }()
	raw, err := client.Dispense("RpcTrafficRouterPlugin")
	if err != nil {
		t.Fatal(err)
	}
	controller := raw.(rpc.TrafficRouterPlugin)
	if err := controller.InitPlugin(); err.HasError() {
		t.Fatal(err)
	}
	if err := controller.SetWeight(rollout(t, myAPI), 25, nil); err.HasError() {
		t.Fatal(err)
	}
	if got := weights(t, f.rules[0]); got != "my-api=75,my-api-canary=25" {
		t.Errorf("= %s", got)
	}
	if controller.Type() != Name {
		t.Errorf("Type() = %q", controller.Type())
	}
}
