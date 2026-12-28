# GosSIP on EC2 with Terraform

Creates a complete GosSIP host in AWS Mumbai (`ap-south-1`) and deploys releases to it. It
implements [`docs/operations.md`](../../docs/operations.md); read that first. It is separate from
[`grafana/terraform`](../../grafana/terraform), with its own state.

**Status:** formatted, validated and tested against a mocked AWS provider. It has not been applied
to a real account yet, so do the first apply in a test environment.

## What it creates

| Part | Resources |
|---|---|
| Network ([`network.tf`](network.tf)) | VPC, one public subnet, internet gateway, S3 endpoint, a fixed network interface and an Elastic IP |
| Firewall ([`firewall.tf`](firewall.tf)) | One security group, see below |
| Host ([`compute.tf`](compute.tf)) | One `t3.medium` on Amazon Linux 2023, encrypted disks, IMDSv2 only, no SSH |
| Storage ([`storage.tf`](storage.tf)) | ECR repository, a separate volume for the recording spool, and a private S3 bucket when a consumer records |
| Secrets ([`secrets.tf`](secrets.tf)) | Admin token, and a control token and signing secret per consumer, generated into Secrets Manager. The values are never in Terraform state |
| Access ([`iam.tf`](iam.tf)) | An instance role limited to its own image, secrets and recording prefixes, plus Session Manager |
| Consumer access ([`peering.tf`](peering.tf), [`gcp-vpn/`](gcp-vpn)) | VPC peering for consumers in AWS; a separate module with a VPN for consumers in Google Cloud. Both optional |
| Deploys ([`deploy.tf`](deploy.tf)) | An SSM document and association that run [`gossip-deploy.sh`](files/gossip-deploy.sh) on the host |
| Monitoring ([`alarms.tf`](alarms.tf)) | Alarms on host status and CPU, SNS topic. Logs stay on the host, see "Logs" |

It is one instance on purpose: the edge keeps its state in memory and SIP is not load-balanced
([ADR 0013](../../docs/adr/0013-single-instance-with-drain.md)).

**Not included:** a CI pipeline that publishes the image, DNS, and the test portal.

### Firewall

| Direction | Port | Open to |
|---|---|---|
| In | UDP 5060 (SIP) | `trunks[*].signalling_cidrs` |
| In | TCP 5060 (SIP) | the same, for trunks with `tcp = true` |
| In | UDP 10000–19999 (RTP) | `trunks[*].media_cidrs` |
| In | TCP 8080 (control API) | `control_client_*`: private networks or security groups only |
| In | TCP 9090 (metrics, health) | `ops_client_*`: private networks or security groups only |
| In | ICMP "fragmentation needed" | everyone; opens no port |
| Out | SIP and RTP | each trunk's own addresses and ports |
| Out | TCP 443, and other ports named in consumer URLs | everyone: consumers, AWS APIs, OTLP, OS packages |

Anything else is dropped. Carrier ranges wider than `/16` are refused. Adding a carrier here only
opens the firewall; its consumer must also push the trunk to the edge.

AWS allows 60 inbound rules per security group by default. Each carrier address uses one for SIP
(two with TCP) and one for RTP.

### Instance size

`t3.medium` (2 vCPU, 4 GiB) is the default. Measured CPU is 1.7 to 4.6 ms per call per second, without
TLS to the consumers or recording
([production-readiness.md](../../docs/production-readiness.md),
[telemetry-design.md section 7](../../docs/telemetry-design.md)). A `t3.medium` includes 0.4 vCPU of
continuous use, so about 80 simultaneous calls at the higher figure. Above that it keeps running at
full speed, but AWS charges for the extra CPU.

Use `c7i.large` (also 2 vCPU and 4 GiB, but not burstable) for steady traffic above that, and
`c7i.xlarge` towards 200 calls. Measure with your own traffic before going live. Changing
`instance_type` stops and starts the host, so drain first with `sudo systemctl stop gossip`.

## Deploy

Needs Terraform 1.11 or later, the AWS CLI with the
[Session Manager plugin](https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-working-with-install-plugin.html),
Docker, and an S3 bucket for the state.

1. **Create the infrastructure**, without an image:

   ```sh
   cd deploy/terraform
   cp backend.hcl.example backend.hcl            # state bucket
   cp terraform.tfvars.example terraform.tfvars  # account, consumers, carriers
   terraform init -backend-config=backend.hcl
   terraform apply
   ```

   Give the `public_ip` output to every carrier for its allowlist.

2. **Push the image** from the release commit, from the repository root:

   ```sh
   REPO=$(terraform -chdir=deploy/terraform output -raw ecr_repository_url)
   VERSION=$(make -s print-version)
   aws ecr get-login-password --region ap-south-1 | docker login --username AWS --password-stdin "${REPO%%/*}"
   docker build --platform linux/amd64 -f deploy/Dockerfile --build-arg VERSION="$VERSION" -t "$REPO:$VERSION" .
   docker push "$REPO:$VERSION"
   aws ecr describe-images --region ap-south-1 --repository-name "${REPO#*/}" \
     --image-ids imageTag="$VERSION" --query 'imageDetails[0].imageDigest' --output text
   ```

3. **Set `image`** in `terraform.tfvars` to that digest and version, and run `terraform apply`. It
   waits until the edge is healthy (`gossip-smoke`).

4. **Give each consumer** its control token and callback secret (`secret_names` output). It then
   pushes its trunks and numbers.

### Later releases and changes

Push a new image, change `image`, apply. **Every change to the image or the edge's configuration
restarts the service on apply.** New calls are refused while live calls finish, for up to
`drain_deadline_seconds` (10 minutes by default), so apply at a quiet time. Firewall changes do not
restart anything.

The host pulls the image and reads the secrets before it touches the running edge. If the new
release is not healthy, the previous one is started again and the apply fails. Set `image` back,
or fix it and apply again.

To see why a deploy failed:

```sh
aws ssm list-command-invocations --region ap-south-1 --details --max-items 1 \
  --instance-id "$(terraform output -raw instance_id)" \
  --query 'CommandInvocations[0].CommandPlugins[0].Output' --output text
```

## Connect the consumers

The control API listens on port 8080 of the host's private address (the `private_ip` output, by
default `10.60.0.10`), so each consumer needs a private path to it. The other direction, callbacks and media, goes to the consumer's
public `https://` and `wss://` URLs and needs nothing here.

### In AWS: VPC peering

For a VPC in the same account and region, set in `terraform.tfvars`:

```hcl
peer_vpcs = {
  agency = {
    vpc_id          = "vpc-..."
    cidr            = "172.31.0.0/16"
    route_table_ids = ["rtb-..."] # the route table of the consumer's subnet
  }
}
control_client_security_group_ids = ["sg-..."] # the consumer's own security group
```

This adds one route to the consumer's route table, to the edge's subnet only. Another account or
region needs a peering accepted on the other side, which this module does not do.

### In Google Cloud: VPN

[`gcp-vpn/`](gcp-vpn) builds a VPN with two tunnels between the edge's VPC and a Google Cloud network,
with BGP. It has its own state, which holds the tunnels' keys, so keep the state bucket private. AWS
and Google both charge for it by the hour.

1. Apply the main module first.
2. Give the consumer VM a reserved internal address, and add it to `control_client_cidrs` in the main
   module, for example `["10.160.0.2/32"]`. Apply.
3. Apply the VPN:

   ```sh
   cd deploy/terraform/gcp-vpn
   gcloud auth application-default login
   cp backend.hcl.example backend.hcl
   cp terraform.tfvars.example terraform.tfvars
   terraform init -backend-config=backend.hcl
   terraform apply
   ```

4. After a few minutes both tunnels should be `UP`: run the `tunnel_status_command` output. Then, from
   the VM, any HTTP answer from the control API shows that the path works:

   ```sh
   curl -sS -o /dev/null -w '%{http_code}\n' http://10.60.0.10:8080/v1/health
   ```

The edge's `vpc_cidr` must not overlap the Google network. The default `10.60.0.0/16` is clear of
Google's automatic ranges (`10.128.0.0/9`).

## Day to day

* **Shell:** the `shell_command` output. The edge is `sudo docker ps`, `sudo docker logs gossip`,
  `systemctl status gossip`.
* **Control API from your machine:** the `control_api_tunnel_command` output.
* **Logs:** `sudo docker logs gossip`. Docker keeps the last 250 MB on the host, and a deploy starts
  a new log. They are not sent anywhere: to have them in Grafana, set `otel` (below) or run a log
  agent on the host. They contain phone numbers.

### Rotate a secret

A token or signing secret can hold two values, new and old, separated by a comma
(`openssl rand -hex 24` makes one). Write `new,old` to it in Secrets Manager, run the
`redeploy_command` output, move the consumer to the new value, then write only `new` and run it
again. Each run restarts the edge with a drain.

### Telemetry

With `otel` set, Terraform creates an empty secret `gossip-<environment>/otel-headers`. Deploys
fail until it has a value, so set `otel` and apply before `image`, or expect one failed deploy that
leaves the running edge untouched. The value is described in
[operations.md section 13.1](../../docs/operations.md#131-variables-and-set-up).

### Rebuild the host

A newer Amazon Linux image does not replace the host by itself. To rebuild it (an outage of several
minutes), run `sudo systemctl stop gossip` on the host and wait for the drain, then:

```sh
terraform apply -var termination_protection=false
terraform apply -var termination_protection=false -replace=aws_instance.edge
terraform apply
```

The Elastic IP, private address, firewall and data volume stay.

Between rebuilds, install OS updates on the host with `sudo dnf upgrade --releasever=latest`, then
reboot it at a quiet time after the same stop.

### Destroy

The Elastic IP and the data volume have `prevent_destroy`, because carriers allowlist the first and
the second may hold recordings that were never uploaded. Remove those two blocks and set
`termination_protection = false` first. S3 refuses to delete a bucket that still has recordings.

## Checks

`make deploy-check` runs what CI runs, without credentials: formatting, `terraform validate`,
`terraform test` ([`tests/module.tftest.hcl`](tests/module.tftest.hcl)) and the deploy script against
fake commands ([`tests/deploy-script-test.sh`](tests/deploy-script-test.sh)). The modules accept Terraform
1.11, but their tests need a later version (CI uses 1.17), because 1.11 cannot mock ephemeral resources.
