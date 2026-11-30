# AWS credentials

Give the guest temporary AWS credentials without sharing your host credentials.
**Choose either `--aws-role` or `--aws-policy` for a launch. You cannot pass both.**

- [Assume an IAM role](#assume-an-iam-role) (`--aws-role`): the guest gets
  credentials for the role you choose, with that role's permissions.
- [Limit your current AWS session with a policy](#limit-your-current-aws-session-with-a-policy)
  (`--aws-policy`): the guest keeps your current AWS identity and can only do
  what both your current session and the task policy allow.

Either option lets you [use AWS inside the VM](#use-aws-inside-the-vm).

## Assume an IAM role

Add the role to global `config.toml` or an approved `.opencode-sandbox.toml`:

```toml
[aws]
role = "arn:aws:iam::123456789012:role/SandboxReadOnly"
profile = "my-sso-profile" # optional host source profile
```

For one launch, pass a role and optionally a host profile:

```sh
opencode-sandbox --aws-role arn:aws:iam::123456789012:role/SandboxReadOnly \
  --aws-profile my-sso-profile
```

- Sign in on the host first if the profile uses SSO. The host identity must
  be allowed to assume the role. Interactive MFA is not supported.
- Flags override each setting individually. Use `--aws-role= --aws-profile=`
  to disable configured AWS access for one launch.
- The guest can **read and use the temporary credentials**. Choose a narrowly
  scoped role, preferably read-only. Don't give the guest your host credentials.

## Limit your current AWS session with a policy

Use `--aws-policy` to narrow your current permissions for a task without
assuming another role. Sign in on the host first. Your profile must provide
temporary AWS credentials and allow `sts:GetScopedCredentials`. If you omit `--aws-profile`,
the launcher uses the configured profile or the host's default credentials.

For example, save this as `task-policy.json` and replace `my-bucket` with your
bucket name. This permits reading objects in the bucket if your host session
already has that permission.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": "s3:GetObject",
      "Resource": "arn:aws:s3:::my-bucket/*"
    }
  ]
}
```

```sh
opencode-sandbox --aws-profile my-sso-profile --aws-policy ./task-policy.json
```

- If a role is set in config, `--aws-policy` replaces it for this launch.
- STS accepts one inline policy of up to 2,048 characters after compaction.
  The launcher reads the file once; relaunch to apply edits.
- The guest can read and copy these credentials. A copy can still be used until
  it expires, even after the sandbox stops. Scoped credentials last up to 15
  minutes at a time and cannot outlive the host session that issued them.

## Use AWS inside the VM

Run `aws` in the guest using its default profile. The region comes from
`AWS_REGION`, `AWS_DEFAULT_REGION`, or the host profile, in that order. The
fallback is `eu-west-1`.

- Allow the [service endpoints](networking.md#allow-or-block-internet-access)
  the guest needs. For example, allow `sts.eu-west-1.amazonaws.com` for
  `aws sts get-caller-identity` in `eu-west-1`. Host sign-in doesn't require
  those endpoints to be allowed in the VM.
- New AWS CLI commands pick up refreshed credentials automatically.
  Restart long-running clients if they cache expired credentials.
- Changes apply on the next launch without VM recreation. Existing guest AWS
  config you created yourself is not overwritten. Move it aside before enabling
  AWS access. When you launch with AWS disabled, sandbox-managed credentials are
  removed.
