# rollouts-plugin-trafficrouter-alb-rule

An [Argo Rollouts](https://argoproj.github.io/rollouts/) traffic router plugin
that runs a canary by setting the weights of an Application Load Balancer's
**existing** listener rules. It needs no Ingress.

Argo Rollouts' built-in ALB support works through an Ingress, which the AWS Load
Balancer Controller turns into the load balancer, its rules and its target
groups. This plugin is for the other arrangement: the load balancer, listeners,
rules and target groups are made by something else - Terraform, CloudFormation,
the console - and pods are registered into the target groups by
`TargetGroupBinding`s. The plugin changes only the weights of the rules'
forward actions.

## How it works

You make two target groups, stable and canary, and listener rules that forward
to the stable one (or to both, with the canary at weight 0). At each step of a
canary the plugin:

1. describes the two target groups, by name or ARN;
2. finds every non-default rule, on every listener of every load balancer the
   stable group is attached to, whose forward action sends requests to the
   stable group;
3. sets each such forward to `stable = 100 - weight` and `canary = weight`,
   keeping the rule's other actions, any other target group in the forward,
   and its stickiness.

Rules are found again on every call rather than remembered, so a rule that
was deleted and made again under a new ARN is weighted at the next reconcile.
A rule already at the step's weight is not modified. When a rollout finishes or
aborts, the controller sets the weight to 0, and the stable group takes every
request again.

Whatever made the rules must leave the weights alone afterwards. With
Terraform, ignore changes to the rule's `action`:

```hcl
resource "aws_lb_listener_rule" "my_api" {
  listener_arn = var.listener_arn
  priority     = 100

  action {
    type = "forward"
    forward {
      target_group {
        arn    = aws_lb_target_group.stable.arn
        weight = 100
      }
      target_group {
        arn    = aws_lb_target_group.canary.arn
        weight = 0
      }
    }
  }

  condition {
    path_pattern {
      values = ["/my-api/*"]
    }
  }

  lifecycle {
    # The weights are Argo Rollouts' to set during a canary.
    ignore_changes = [action]
  }
}
```

## Install

Register the plugin in the controller's `argo-rollouts-config` ConfigMap, by a
release's URL and the binary's SHA-256 from that release's `SHA256SUMS`:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argo-rollouts-config
  namespace: argo-rollouts
data:
  trafficRouterPlugins: |-
    - name: "splable-oss/alb-rule"
      location: "https://github.com/splable-oss/rollouts-plugin-trafficrouter-alb-rule/releases/download/v0.1.0/rollouts-plugin-trafficrouter-alb-rule-linux-amd64"
      sha256: "<from SHA256SUMS>"
```

The name must be `splable-oss/alb-rule`: it is the key a Rollout's
configuration is read from. Binaries are published for `linux/amd64` and
`linux/arm64`. Restart the controller after changing the ConfigMap.

### AWS permissions

The plugin calls AWS as the Rollouts controller, with whatever credentials the
AWS SDK's default chain finds in its pod: EKS Pod Identity, IRSA, or the
node's role. The region comes from the same place (`AWS_REGION`). It needs:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "FindTheRules",
      "Effect": "Allow",
      "Action": [
        "elasticloadbalancing:DescribeTargetGroups",
        "elasticloadbalancing:DescribeListeners",
        "elasticloadbalancing:DescribeRules"
      ],
      "Resource": "*"
    },
    {
      "Sid": "WeightTheRules",
      "Effect": "Allow",
      "Action": "elasticloadbalancing:ModifyRule",
      "Resource": "arn:aws:elasticloadbalancing:*:123456789012:listener-rule/app/*/*/*/*",
      "Condition": {
        "Null": { "aws:ResourceTag/my-team-component": "false" }
      }
    }
  ]
}
```

The `Describe*` calls cannot be narrowed by resource. Narrow `ModifyRule` to the
rules you want canaries to change, by a tag those rules carry as above or by
their load balancer's ARN.

## Use

In a Rollout, name both Services and the plugin's two target groups. Each
Service is bound to its target group by a `TargetGroupBinding`, so the
canary group holds the canary's pods and the stable group the stable's:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Rollout
metadata:
  name: my-api
spec:
  replicas: 4
  strategy:
    canary:
      stableService: my-api
      canaryService: my-api-canary
      trafficRouting:
        plugins:
          splable-oss/alb-rule:
            stableTargetGroup: my-api
            canaryTargetGroup: my-api-canary
      steps:
        - setWeight: 10
        - pause: { duration: 2m }
        - setWeight: 50
        - pause: { duration: 2m }
  # selector and template as for any Rollout
```

| Option              | Required | Means                                                                        |
| ------------------- | -------- | ---------------------------------------------------------------------------- |
| `stableTargetGroup` | yes      | The stable target group, by name or ARN. Rules forwarding to it are weighted |
| `canaryTargetGroup` | yes      | The canary target group, by name or ARN                                      |

A name is resolved to its ARN once and kept; if that ARN stops existing, the
name is looked up again.

## What it does not do

- **Header routes and mirroring.** `setHeaderRoute` and `setMirrorRoute` steps
  are refused: the rules' conditions belong to whatever made them, and an ALB
  does not mirror.
- **Experiments' additional destinations.** A weight to a third group is
  refused.
- **Making anything.** If no rule forwards to the stable group, each call
  fails with `no listener rule forwards to target group <name>` until one
  does; the controller retries.

Argo Rollouts' plugin system is marked alpha. This plugin is tested against
Argo Rollouts v1.10.2, the version in `go.mod`.

## Develop

```sh
go test -race ./...
golangci-lint run ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath .
```

The tests run the plugin against a fake Elastic Load Balancing API, and once
through go-plugin's RPC as the controller calls it.

## Licence

MIT - see [LICENSE](LICENSE).
