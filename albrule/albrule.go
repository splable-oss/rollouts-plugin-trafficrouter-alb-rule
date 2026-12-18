// Package albrule is an Argo Rollouts traffic router that moves a canary's
// share of requests by changing the weights of an Application Load
// Balancer's listener rules.
//
// It manages no load balancer, listener, rule or target group: those are
// made by whatever made them - Terraform, CloudFormation, the console - with
// each rule forwarding to the stable target group. The plugin finds every
// non-default rule forwarding to the stable target group, on every listener
// of every load balancer that group is attached to, and sets each one's
// forward to the two groups at the step's weight. Rules are found again on
// every call, so a rule that was deleted and made again, under a new ARN,
// is picked up at the next reconcile.
package albrule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	elbv2 "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"

	"github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	"github.com/argoproj/argo-rollouts/utils/plugin/types"
)

// Name is the key a Rollout's trafficRouting.plugins names this plugin by,
// which must match the name it is registered under in argo-rollouts-config.
const Name = "splable-oss/alb-rule"

// ELB is the part of the Elastic Load Balancing v2 API the plugin calls.
type ELB interface {
	DescribeTargetGroups(ctx context.Context, in *elbv2.DescribeTargetGroupsInput, opts ...func(*elbv2.Options)) (*elbv2.DescribeTargetGroupsOutput, error)
	DescribeListeners(ctx context.Context, in *elbv2.DescribeListenersInput, opts ...func(*elbv2.Options)) (*elbv2.DescribeListenersOutput, error)
	DescribeRules(ctx context.Context, in *elbv2.DescribeRulesInput, opts ...func(*elbv2.Options)) (*elbv2.DescribeRulesOutput, error)
	ModifyRule(ctx context.Context, in *elbv2.ModifyRuleInput, opts ...func(*elbv2.Options)) (*elbv2.ModifyRuleOutput, error)
}

// Config is a Rollout's configuration for the plugin, under
// spec.strategy.canary.trafficRouting.plugins["splable-oss/alb-rule"].
type Config struct {
	// StableTargetGroup and CanaryTargetGroup name the two target groups, by
	// name or ARN. Rules forwarding to the stable group are the ones changed.
	StableTargetGroup string `json:"stableTargetGroup"`
	CanaryTargetGroup string `json:"canaryTargetGroup"`
}

// Plugin implements Argo Rollouts' traffic router plugin interface.
type Plugin struct {
	// NewELB returns the client, called once from InitPlugin.
	NewELB func(ctx context.Context) (ELB, error)
	// Timeout bounds each call the controller makes; 30 seconds when zero.
	Timeout time.Duration

	elb ELB

	// arns caches each target group's ARN by name, since a group outlives
	// the rules forwarding to it. A group not found drops its entry.
	mu   sync.Mutex
	arns map[string]string
}

// InitPlugin makes the AWS client from the controller's own credentials.
func (p *Plugin) InitPlugin() types.RpcError {
	elb, err := p.NewELB(context.Background())
	if err != nil {
		return rpcError(fmt.Errorf("creating the Elastic Load Balancing client: %w", err))
	}
	p.elb = elb
	p.arns = map[string]string{}
	return types.RpcError{}
}

// UpdateHash has nothing to do: the stable and canary Services, not the
// plugin, select pods by hash.
func (p *Plugin) UpdateHash(_ *v1alpha1.Rollout, _, _ string, _ []v1alpha1.WeightDestination) types.RpcError {
	return types.RpcError{}
}

// SetWeight sets every rule forwarding to the stable target group to send
// desiredWeight percent of its requests to the canary group and the rest to
// the stable one. A rule already at that weight is left alone.
func (p *Plugin) SetWeight(ro *v1alpha1.Rollout, desiredWeight int32, extra []v1alpha1.WeightDestination) types.RpcError {
	if len(extra) > 0 {
		return rpcError(errors.New("additional weighted destinations (experiments) are not supported"))
	}
	ctx, cancel := p.context()
	defer cancel()
	groups, rules, err := p.rules(ctx, ro)
	if err != nil {
		return rpcError(err)
	}
	for _, r := range rules {
		actions, changed := weighted(r.Actions, groups, desiredWeight)
		if !changed {
			continue
		}
		if _, err := p.elb.ModifyRule(ctx, &elbv2.ModifyRuleInput{RuleArn: r.RuleArn, Actions: actions}); err != nil {
			return rpcError(fmt.Errorf("setting rule %s to %d%%: %w", aws.ToString(r.RuleArn), desiredWeight, err))
		}
	}
	return types.RpcError{}
}

// VerifyWeight says whether every rule forwarding to the stable target
// group is at desiredWeight.
func (p *Plugin) VerifyWeight(ro *v1alpha1.Rollout, desiredWeight int32, extra []v1alpha1.WeightDestination) (types.RpcVerified, types.RpcError) {
	if len(extra) > 0 {
		return types.NotVerified, rpcError(errors.New("additional weighted destinations (experiments) are not supported"))
	}
	ctx, cancel := p.context()
	defer cancel()
	groups, rules, err := p.rules(ctx, ro)
	if err != nil {
		return types.NotVerified, rpcError(err)
	}
	for _, r := range rules {
		if _, changed := weighted(r.Actions, groups, desiredWeight); changed {
			return types.NotVerified, types.RpcError{}
		}
	}
	return types.Verified, types.RpcError{}
}

// SetHeaderRoute is not supported: a listener rule's conditions are its
// owner's, and the plugin changes only weights.
func (p *Plugin) SetHeaderRoute(_ *v1alpha1.Rollout, route *v1alpha1.SetHeaderRoute) types.RpcError {
	if route == nil {
		return types.RpcError{}
	}
	return rpcError(errors.New("setHeaderRoute is not supported"))
}

// SetMirrorRoute is not supported: Application Load Balancers do not mirror.
func (p *Plugin) SetMirrorRoute(_ *v1alpha1.Rollout, route *v1alpha1.SetMirrorRoute) types.RpcError {
	if route == nil {
		return types.RpcError{}
	}
	return rpcError(errors.New("setMirrorRoute is not supported"))
}

// RemoveManagedRoutes has nothing to remove, since the plugin adds no
// header or mirror routes. Aborting a rollout sets the weight to 0 through
// SetWeight.
func (p *Plugin) RemoveManagedRoutes(_ *v1alpha1.Rollout) types.RpcError {
	return types.RpcError{}
}

// Type names the plugin in the controller's logs.
func (p *Plugin) Type() string { return Name }

func (p *Plugin) context() (context.Context, context.CancelFunc) {
	timeout := p.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	return context.WithTimeout(context.Background(), timeout)
}

// targetGroups are the stable and canary groups' ARNs.
type targetGroups struct{ stable, canary string }

// rules are the non-default rules forwarding to the Rollout's stable target
// group, on every listener of every load balancer it is attached to.
func (p *Plugin) rules(ctx context.Context, ro *v1alpha1.Rollout) (targetGroups, []elbtypes.Rule, error) {
	cfg, err := config(ro)
	if err != nil {
		return targetGroups{}, nil, err
	}
	stable, err := p.targetGroup(ctx, cfg.StableTargetGroup)
	if err != nil {
		return targetGroups{}, nil, err
	}
	canary, err := p.targetGroup(ctx, cfg.CanaryTargetGroup)
	if err != nil {
		return targetGroups{}, nil, err
	}
	groups := targetGroups{stable: aws.ToString(stable.TargetGroupArn), canary: aws.ToString(canary.TargetGroupArn)}

	var out []elbtypes.Rule
	for _, lb := range stable.LoadBalancerArns {
		listeners := elbv2.NewDescribeListenersPaginator(p.elb, &elbv2.DescribeListenersInput{LoadBalancerArn: aws.String(lb)})
		for listeners.HasMorePages() {
			page, err := listeners.NextPage(ctx)
			if err != nil {
				return groups, nil, fmt.Errorf("listing the listeners of %s: %w", lb, err)
			}
			for _, l := range page.Listeners {
				rules, err := p.listenerRules(ctx, aws.ToString(l.ListenerArn))
				if err != nil {
					return groups, nil, err
				}
				for _, r := range rules {
					if !aws.ToBool(r.IsDefault) && forwardsTo(r.Actions, groups.stable) {
						out = append(out, r)
					}
				}
			}
		}
	}
	if len(out) == 0 {
		return groups, nil, fmt.Errorf("no listener rule forwards to target group %s", cfg.StableTargetGroup)
	}
	return groups, out, nil
}

// listenerRules pages through DescribeRules, which has no paginator.
func (p *Plugin) listenerRules(ctx context.Context, listener string) ([]elbtypes.Rule, error) {
	var out []elbtypes.Rule
	var marker *string
	for {
		page, err := p.elb.DescribeRules(ctx, &elbv2.DescribeRulesInput{ListenerArn: aws.String(listener), Marker: marker})
		if err != nil {
			return nil, fmt.Errorf("listing the rules of %s: %w", listener, err)
		}
		out = append(out, page.Rules...)
		if aws.ToString(page.NextMarker) == "" {
			return out, nil
		}
		marker = page.NextMarker
	}
}

// targetGroup describes a group by name or ARN. The ARN a name resolves to
// is kept, so later calls describe by ARN; a group no longer found by it is
// looked up by name again.
func (p *Plugin) targetGroup(ctx context.Context, ref string) (elbtypes.TargetGroup, error) {
	p.mu.Lock()
	arn, known := p.arns[ref]
	p.mu.Unlock()
	if strings.HasPrefix(ref, "arn:") {
		arn, known = ref, true
	}
	if known {
		out, err := p.elb.DescribeTargetGroups(ctx, &elbv2.DescribeTargetGroupsInput{TargetGroupArns: []string{arn}})
		var notFound *elbtypes.TargetGroupNotFoundException
		switch {
		case err == nil && len(out.TargetGroups) == 1:
			return out.TargetGroups[0], nil
		case strings.HasPrefix(ref, "arn:") || (err != nil && !errors.As(err, &notFound)):
			return elbtypes.TargetGroup{}, fmt.Errorf("describing target group %s: %w", ref, err)
		}
		p.mu.Lock()
		delete(p.arns, ref)
		p.mu.Unlock()
	}
	out, err := p.elb.DescribeTargetGroups(ctx, &elbv2.DescribeTargetGroupsInput{Names: []string{ref}})
	if err != nil {
		return elbtypes.TargetGroup{}, fmt.Errorf("describing target group %s: %w", ref, err)
	}
	if len(out.TargetGroups) != 1 {
		return elbtypes.TargetGroup{}, fmt.Errorf("target group %s: %d found", ref, len(out.TargetGroups))
	}
	p.mu.Lock()
	p.arns[ref] = aws.ToString(out.TargetGroups[0].TargetGroupArn)
	p.mu.Unlock()
	return out.TargetGroups[0], nil
}

// config is the Rollout's configuration for the plugin.
func config(ro *v1alpha1.Rollout) (Config, error) {
	var cfg Config
	canary := ro.Spec.Strategy.Canary
	if canary == nil || canary.TrafficRouting == nil {
		return cfg, errors.New("the rollout has no canary traffic routing")
	}
	raw, ok := canary.TrafficRouting.Plugins[Name]
	if !ok {
		return cfg, fmt.Errorf("the rollout's trafficRouting.plugins has no %q", Name)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("reading the %s configuration: %w", Name, err)
	}
	if cfg.StableTargetGroup == "" || cfg.CanaryTargetGroup == "" {
		return cfg, errors.New("stableTargetGroup and canaryTargetGroup are both required")
	}
	if cfg.StableTargetGroup == cfg.CanaryTargetGroup {
		return cfg, errors.New("stableTargetGroup and canaryTargetGroup must differ")
	}
	return cfg, nil
}

// forwardsTo says whether any forward action sends requests to group.
func forwardsTo(actions []elbtypes.Action, group string) bool {
	for _, a := range actions {
		if a.Type != elbtypes.ActionTypeEnumForward {
			continue
		}
		if aws.ToString(a.TargetGroupArn) == group {
			return true
		}
		if a.ForwardConfig != nil && slices.ContainsFunc(a.ForwardConfig.TargetGroups, func(t elbtypes.TargetGroupTuple) bool {
			return aws.ToString(t.TargetGroupArn) == group
		}) {
			return true
		}
	}
	return false
}

// weighted is actions with each forward to the stable group sending weight
// percent to the canary group and the rest to the stable group, keeping any
// other group it forwards to and its stickiness. changed is false when every
// such forward already does.
func weighted(actions []elbtypes.Action, groups targetGroups, weight int32) ([]elbtypes.Action, bool) {
	out := make([]elbtypes.Action, 0, len(actions))
	changed := false
	for _, a := range actions {
		if a.Type != elbtypes.ActionTypeEnumForward || !forwardsTo([]elbtypes.Action{a}, groups.stable) {
			out = append(out, a)
			continue
		}
		want := []elbtypes.TargetGroupTuple{
			{TargetGroupArn: aws.String(groups.stable), Weight: aws.Int32(100 - weight)},
			{TargetGroupArn: aws.String(groups.canary), Weight: aws.Int32(weight)},
		}
		var stickiness *elbtypes.TargetGroupStickinessConfig
		var have []elbtypes.TargetGroupTuple
		if a.ForwardConfig != nil {
			stickiness = a.ForwardConfig.TargetGroupStickinessConfig
			have = a.ForwardConfig.TargetGroups
			for _, t := range have {
				if arn := aws.ToString(t.TargetGroupArn); arn != groups.stable && arn != groups.canary {
					want = append(want, t)
				}
			}
		}
		if !sameWeights(have, want) {
			changed = true
		}
		// TargetGroupArn and ForwardConfig may not both be given to
		// ModifyRule, so the forward is always restated as a ForwardConfig.
		out = append(out, elbtypes.Action{
			Type:          elbtypes.ActionTypeEnumForward,
			Order:         a.Order,
			ForwardConfig: &elbtypes.ForwardActionConfig{TargetGroups: want, TargetGroupStickinessConfig: stickiness},
		})
	}
	return out, changed
}

// sameWeights says whether two forwards send the same weight to each group,
// in any order.
func sameWeights(a, b []elbtypes.TargetGroupTuple) bool {
	if len(a) != len(b) {
		return false
	}
	weights := map[string]int32{}
	for _, t := range a {
		weights[aws.ToString(t.TargetGroupArn)] = aws.ToInt32(t.Weight)
	}
	for _, t := range b {
		w, ok := weights[aws.ToString(t.TargetGroupArn)]
		if !ok || w != aws.ToInt32(t.Weight) {
			return false
		}
	}
	return true
}

func rpcError(err error) types.RpcError { return types.RpcError{ErrorString: err.Error()} }
