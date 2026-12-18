package albrule

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	elbv2 "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"

	"github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	"github.com/argoproj/argo-rollouts/utils/plugin/types"
)

const (
	lbARN       = "arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/my-alb/1111"
	listenerARN = "arn:aws:elasticloadbalancing:us-east-1:123456789012:listener/app/my-alb/1111/2222"
	stableARN   = "arn:aws:elasticloadbalancing:us-east-1:123456789012:targetgroup/my-api/aaaa"
	canaryARN   = "arn:aws:elasticloadbalancing:us-east-1:123456789012:targetgroup/my-api-canary/bbbb"
	otherARN    = "arn:aws:elasticloadbalancing:us-east-1:123456789012:targetgroup/other/cccc"
)

// fakeELB is one load balancer with one listener, its rules, and three
// target groups.
type fakeELB struct {
	rules     []elbtypes.Rule
	modified  []*elbv2.ModifyRuleInput
	described []elbv2.DescribeTargetGroupsInput
	// pageSize splits DescribeRules into pages when set.
	pageSize int
	// gone makes a target group ARN not found, as a recreated group's old one is.
	gone map[string]bool
}

func (f *fakeELB) DescribeTargetGroups(_ context.Context, in *elbv2.DescribeTargetGroupsInput, _ ...func(*elbv2.Options)) (*elbv2.DescribeTargetGroupsOutput, error) {
	f.described = append(f.described, *in)
	groups := map[string]elbtypes.TargetGroup{
		"my-api":        {TargetGroupArn: aws.String(stableARN), TargetGroupName: aws.String("my-api"), LoadBalancerArns: []string{lbARN}},
		"my-api-canary": {TargetGroupArn: aws.String(canaryARN), TargetGroupName: aws.String("my-api-canary"), LoadBalancerArns: []string{lbARN}},
		"other":         {TargetGroupArn: aws.String(otherARN), TargetGroupName: aws.String("other"), LoadBalancerArns: []string{lbARN}},
	}
	out := &elbv2.DescribeTargetGroupsOutput{}
	for _, name := range in.Names {
		g, ok := groups[name]
		if !ok {
			return nil, &elbtypes.TargetGroupNotFoundException{Message: aws.String("not found")}
		}
		out.TargetGroups = append(out.TargetGroups, g)
	}
	for _, arn := range in.TargetGroupArns {
		found := false
		for _, g := range groups {
			if aws.ToString(g.TargetGroupArn) == arn && !f.gone[arn] {
				out.TargetGroups, found = append(out.TargetGroups, g), true
			}
		}
		if !found {
			return nil, &elbtypes.TargetGroupNotFoundException{Message: aws.String("not found")}
		}
	}
	return out, nil
}

func (f *fakeELB) DescribeListeners(_ context.Context, in *elbv2.DescribeListenersInput, _ ...func(*elbv2.Options)) (*elbv2.DescribeListenersOutput, error) {
	if aws.ToString(in.LoadBalancerArn) != lbARN {
		return &elbv2.DescribeListenersOutput{}, nil
	}
	return &elbv2.DescribeListenersOutput{Listeners: []elbtypes.Listener{{ListenerArn: aws.String(listenerARN)}}}, nil
}

func (f *fakeELB) DescribeRules(_ context.Context, in *elbv2.DescribeRulesInput, _ ...func(*elbv2.Options)) (*elbv2.DescribeRulesOutput, error) {
	if f.pageSize == 0 {
		return &elbv2.DescribeRulesOutput{Rules: f.rules}, nil
	}
	start := 0
	if in.Marker != nil {
		_, _ = fmt.Sscan(*in.Marker, &start)
	}
	end := min(start+f.pageSize, len(f.rules))
	out := &elbv2.DescribeRulesOutput{Rules: f.rules[start:end]}
	if end < len(f.rules) {
		out.NextMarker = aws.String(fmt.Sprint(end))
	}
	return out, nil
}

func (f *fakeELB) ModifyRule(_ context.Context, in *elbv2.ModifyRuleInput, _ ...func(*elbv2.Options)) (*elbv2.ModifyRuleOutput, error) {
	for _, a := range in.Actions {
		if a.TargetGroupArn != nil && a.ForwardConfig != nil {
			return nil, fmt.Errorf("ValidationError: TargetGroupArn and ForwardConfig both given")
		}
	}
	f.modified = append(f.modified, in)
	for i, r := range f.rules {
		if aws.ToString(r.RuleArn) == aws.ToString(in.RuleArn) {
			f.rules[i].Actions = in.Actions
		}
	}
	return &elbv2.ModifyRuleOutput{}, nil
}

func forwardTo(arn string) []elbtypes.Action {
	return []elbtypes.Action{{Type: elbtypes.ActionTypeEnumForward, Order: aws.Int32(1), TargetGroupArn: aws.String(arn)}}
}

func rule(arn string, actions []elbtypes.Action) elbtypes.Rule {
	return elbtypes.Rule{RuleArn: aws.String(arn), Actions: actions, IsDefault: aws.Bool(false)}
}

func rollout(t *testing.T, cfg any) *v1alpha1.Rollout {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &v1alpha1.Rollout{Spec: v1alpha1.RolloutSpec{Strategy: v1alpha1.RolloutStrategy{Canary: &v1alpha1.CanaryStrategy{
		TrafficRouting: &v1alpha1.RolloutTrafficRouting{Plugins: map[string]json.RawMessage{Name: raw}},
	}}}}
}

var myAPI = Config{StableTargetGroup: "my-api", CanaryTargetGroup: "my-api-canary"}

func plugin(t *testing.T, f *fakeELB) *Plugin {
	t.Helper()
	p := &Plugin{NewELB: func(context.Context) (ELB, error) { return f, nil }}
	if err := p.InitPlugin(); err.HasError() {
		t.Fatal(err)
	}
	return p
}

// weights is each group's weight in a rule's forward, as "name=weight".
func weights(t *testing.T, r elbtypes.Rule) string {
	t.Helper()
	var out []string
	for _, a := range r.Actions {
		if a.Type != elbtypes.ActionTypeEnumForward {
			out = append(out, string(a.Type))
			continue
		}
		if a.ForwardConfig == nil {
			out = append(out, nameOf(aws.ToString(a.TargetGroupArn)))
			continue
		}
		for _, g := range a.ForwardConfig.TargetGroups {
			out = append(out, fmt.Sprintf("%s=%d", nameOf(aws.ToString(g.TargetGroupArn)), aws.ToInt32(g.Weight)))
		}
	}
	return strings.Join(out, ",")
}

func nameOf(arn string) string { return strings.Split(arn, "/")[1] }

// Every rule forwarding to the stable group is weighted, the default rule
// and a rule forwarding elsewhere are not, and the weight moves step by step.
func TestSetWeightWeightsEveryRuleForwardingToTheStableGroup(t *testing.T) {
	f := &fakeELB{rules: []elbtypes.Rule{
		rule("r1", forwardTo(stableARN)),
		rule("r2", forwardTo(stableARN)),
		rule("r3", forwardTo(otherARN)),
		{RuleArn: aws.String("default"), Actions: forwardTo(stableARN), IsDefault: aws.Bool(true)},
	}}
	p := plugin(t, f)
	ro := rollout(t, myAPI)

	if err := p.SetWeight(ro, 10, nil); err.HasError() {
		t.Fatal(err)
	}
	for i, want := range []string{"my-api=90,my-api-canary=10", "my-api=90,my-api-canary=10", "other", "my-api"} {
		if got := weights(t, f.rules[i]); got != want {
			t.Errorf("%s = %s, want %s", aws.ToString(f.rules[i].RuleArn), got, want)
		}
	}
	if v, err := p.VerifyWeight(ro, 10, nil); v != types.Verified || err.HasError() {
		t.Errorf("VerifyWeight(10) = %v, %v", v, err)
	}
	if v, _ := p.VerifyWeight(ro, 25, nil); v != types.NotVerified {
		t.Errorf("VerifyWeight(25) = %v before it was set", v)
	}

	// A rollout aborted or finished goes back to the stable group alone.
	if err := p.SetWeight(ro, 0, nil); err.HasError() {
		t.Fatal(err)
	}
	if got := weights(t, f.rules[0]); got != "my-api=100,my-api-canary=0" {
		t.Errorf("after 0: %s", got)
	}
}

// A reconcile at the weight already set changes nothing, so the controller's
// repeated calls cost a describe and no write.
func TestSetWeightLeavesARuleAlreadyAtTheWeight(t *testing.T) {
	f := &fakeELB{rules: []elbtypes.Rule{rule("r1", forwardTo(stableARN))}}
	p := plugin(t, f)
	ro := rollout(t, myAPI)
	for range 3 {
		if err := p.SetWeight(ro, 25, nil); err.HasError() {
			t.Fatal(err)
		}
	}
	if len(f.modified) != 1 {
		t.Errorf("modified %d times, want once", len(f.modified))
	}
}

// A rule made again - by its owner overnight, say - forwards to the stable
// group alone, and the next reconcile weights it again.
func TestARuleMadeAgainIsWeightedAgain(t *testing.T) {
	f := &fakeELB{rules: []elbtypes.Rule{rule("r1", forwardTo(stableARN))}}
	p := plugin(t, f)
	ro := rollout(t, myAPI)
	if err := p.SetWeight(ro, 50, nil); err.HasError() {
		t.Fatal(err)
	}
	f.rules = []elbtypes.Rule{rule("r1-new", forwardTo(stableARN))}
	if v, _ := p.VerifyWeight(ro, 50, nil); v != types.NotVerified {
		t.Error("a rule made again verified as weighted")
	}
	if err := p.SetWeight(ro, 50, nil); err.HasError() {
		t.Fatal(err)
	}
	if got := weights(t, f.rules[0]); got != "my-api=50,my-api-canary=50" {
		t.Errorf("rule made again = %s", got)
	}
}

// Other actions, another group in the forward, and stickiness survive.
func TestSetWeightKeepsTheRestOfTheRule(t *testing.T) {
	sticky := &elbtypes.TargetGroupStickinessConfig{Enabled: aws.Bool(true), DurationSeconds: aws.Int32(60)}
	f := &fakeELB{rules: []elbtypes.Rule{rule("r1", []elbtypes.Action{
		{Type: elbtypes.ActionTypeEnumAuthenticateOidc, Order: aws.Int32(1)},
		{Type: elbtypes.ActionTypeEnumForward, Order: aws.Int32(2), ForwardConfig: &elbtypes.ForwardActionConfig{
			TargetGroups: []elbtypes.TargetGroupTuple{
				{TargetGroupArn: aws.String(stableARN), Weight: aws.Int32(100)},
				{TargetGroupArn: aws.String(otherARN), Weight: aws.Int32(5)},
			},
			TargetGroupStickinessConfig: sticky,
		}},
	})}}
	p := plugin(t, f)
	if err := p.SetWeight(rollout(t, myAPI), 20, nil); err.HasError() {
		t.Fatal(err)
	}
	if got := weights(t, f.rules[0]); got != "authenticate-oidc,my-api=80,my-api-canary=20,other=5" {
		t.Errorf("= %s", got)
	}
	a := f.modified[0].Actions[1]
	if aws.ToInt32(a.Order) != 2 || a.ForwardConfig.TargetGroupStickinessConfig != sticky {
		t.Errorf("order %d, stickiness %+v", aws.ToInt32(a.Order), a.ForwardConfig.TargetGroupStickinessConfig)
	}
}

// Every page of a listener's rules is read.
func TestEveryPageOfRulesIsRead(t *testing.T) {
	var rules []elbtypes.Rule
	for i := range 5 {
		rules = append(rules, rule(fmt.Sprint("r", i), forwardTo(otherARN)))
	}
	rules = append(rules, rule("last", forwardTo(stableARN)))
	f := &fakeELB{rules: rules, pageSize: 2}
	p := plugin(t, f)
	if err := p.SetWeight(rollout(t, myAPI), 10, nil); err.HasError() {
		t.Fatal(err)
	}
	if len(f.modified) != 1 || aws.ToString(f.modified[0].RuleArn) != "last" {
		t.Errorf("modified %+v, want the rule on the last page", f.modified)
	}
}

// A name is resolved once and then described by ARN; a group made again
// under a new ARN is found by name again.
func TestTargetGroupNamesAreResolvedOnce(t *testing.T) {
	f := &fakeELB{rules: []elbtypes.Rule{rule("r1", forwardTo(stableARN))}}
	p := plugin(t, f)
	ro := rollout(t, myAPI)
	_ = p.SetWeight(ro, 10, nil)
	_ = p.SetWeight(ro, 20, nil)
	byName := 0
	for _, d := range f.described {
		byName += len(d.Names)
	}
	if byName != 2 {
		t.Errorf("described by name %d times, want 2 (once per group)", byName)
	}
	f.gone = map[string]bool{stableARN: true}
	if err := p.SetWeight(ro, 30, nil); err.HasError() {
		t.Fatalf("after the stable ARN went: %v", err)
	}
}

// What the plugin refuses, and says why.
func TestRefusals(t *testing.T) {
	f := &fakeELB{rules: []elbtypes.Rule{rule("r1", forwardTo(otherARN))}}
	p := plugin(t, f)
	for name, c := range map[string]struct {
		ro   *v1alpha1.Rollout
		want string
	}{
		"no rule":            {rollout(t, myAPI), "no listener rule forwards to target group my-api"},
		"no canary group":    {rollout(t, Config{StableTargetGroup: "my-api"}), "both required"},
		"the same group":     {rollout(t, Config{StableTargetGroup: "my-api", CanaryTargetGroup: "my-api"}), "must differ"},
		"an unknown group":   {rollout(t, Config{StableTargetGroup: "nope", CanaryTargetGroup: "my-api-canary"}), "describing target group nope"},
		"no plugin config":   {&v1alpha1.Rollout{Spec: v1alpha1.RolloutSpec{Strategy: v1alpha1.RolloutStrategy{Canary: &v1alpha1.CanaryStrategy{TrafficRouting: &v1alpha1.RolloutTrafficRouting{}}}}}, `has no "splable-oss/alb-rule"`},
		"no traffic routing": {&v1alpha1.Rollout{}, "no canary traffic routing"},
	} {
		if err := p.SetWeight(c.ro, 10, nil); !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %q, want %q", name, err.Error(), c.want)
		}
	}
	if err := p.SetWeight(rollout(t, myAPI), 10, []v1alpha1.WeightDestination{{Weight: 5}}); !err.HasError() {
		t.Error("additional destinations were accepted")
	}
	if err := p.SetHeaderRoute(rollout(t, myAPI), &v1alpha1.SetHeaderRoute{Name: "h"}); !err.HasError() {
		t.Error("a header route was accepted")
	}
	if err := p.SetHeaderRoute(rollout(t, myAPI), nil); err.HasError() {
		t.Errorf("no header route: %v", err)
	}
}
