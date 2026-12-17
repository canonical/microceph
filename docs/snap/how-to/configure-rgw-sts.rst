.. meta::
   :description: Enable STS on the MicroCeph Tentacle gateway and verify temporary S3 credentials for an IAM role.

.. _configure-rgw-sts:

Configure STS for temporary S3 access
=====================================

Enable Security Token Service (STS) in the Ceph Object Gateway (RGW) on
MicroCeph Tentacle. STS lets a user or application take on an IAM role and
receive short-lived S3 credentials for that role. Use ``AssumeRole`` if the
caller already has S3 credentials, or ``AssumeRoleWithWebIdentity`` if the
caller has a token from an OpenID Connect (OIDC) provider. See
:ref:`rgw-s3-authentication` for the supported flows.

Before you begin
----------------

- :ref:`Enable RGW with an HTTPS endpoint <enable-rgw-https>`.
- To set up the role, use an RGW account root user or an IAM user in the account
  with ``iam:CreateRole`` and ``iam:PutRolePolicy`` permissions. For web identity,
  the setup user also needs ``iam:CreateOpenIDConnectProvider``. For instructions
  on creating an account and its root user, see `Ceph's RGW account setup`_.
  Run its administrative commands with ``sudo microceph.radosgw-admin``. For
  delegated permissions, see `Ceph's IAM authorization guide`_.
- If you use web identity, check that RGW can reach the provider's HTTPS
  discovery document and signing keys. The discovery document tells RGW
  where to find the keys it uses to verify tokens.

Enable STS
----------

On a trusted machine, generate a key with
``microceph.ceph-authtool --gen-print-key``, which is included in the MicroCeph
snap. With the standalone Ceph utilities, use ``ceph-authtool --gen-print-key``.
The key encrypts and decrypts STS session tokens. All RGW instances in the
same zone must use the same key. In a multisite deployment, use the same key
in every zone in the realm.

Run the following commands once, in a root Bash shell on a trusted MicroCeph
cluster member. Enter the generated key at the hidden prompt. The commands
send the key to Ceph through standard input, keeping it out of shell history
and command-line arguments. Ceph stores the key in the cluster configuration.
Keep configuration output that includes the key private. Some Tentacle
releases return ``sts`` as the default when no key has been configured.

.. code-block:: bash

   (
       set +x
       IFS= read -rs -p 'STS key: ' sts_key || exit 1
       printf '\n'
       [[ -n "$sts_key" ]] || exit 1
       rgw=client.radosgw.gateway
       saved_key=$(microceph.ceph config get "$rgw" rgw_sts_key) || exit 1
       if [[ -z "$saved_key" || "$saved_key" == "sts" ]]; then
           printf '[%s]\nrgw_sts_key = %s\n' "$rgw" "$sts_key" |
               microceph.ceph config assimilate-conf -i - >/dev/null || exit 1
           saved_key=$(microceph.ceph config get "$rgw" rgw_sts_key) || exit 1
       fi
       if [[ "$saved_key" != "$sts_key" ]]; then
           printf '%s\n' 'The configured STS key does not match the supplied key.' >&2
           exit 1
       fi
       microceph.ceph config set "$rgw" rgw_s3_auth_use_sts true
   )

The commands preserve an existing key. If the keys differ, verify the
configured key before enabling STS.

On each RGW host, restart the service. If you have multiple RGW instances,
restart them one at a time and check that each is serving requests before
moving to the next.

.. code-block:: shell

   sudo snap restart microceph.rgw

During the rolling restart, requests to issue or use temporary credentials
may fail on instances that still use the old configuration. After all RGW
instances have restarted, verify STS on each instance before relying on it
across the gateway endpoint.

To rotate a key set by this procedure, pause requests that issue or use
temporary credentials across the gateways that share the key. For example,
drain each affected gateway from the client-facing load balancer and wait
for active requests to finish. Pause requests from clients that connect
directly to those gateways as well.

In a root Bash shell, remove the old key with
``microceph.ceph config rm client.radosgw.gateway rgw_sts_key``. Run the key
setup above with the same replacement key on each cluster in the realm,
then restart the gateways and verify STS before resuming traffic. Replacing
the key invalidates existing session tokens. Clients must request fresh
temporary credentials.

Create a role and request credentials
-------------------------------------

Follow `Ceph's STS examples`_ for the API calls. Point your IAM, STS and S3
clients at your RGW HTTPS endpoint, not at AWS.

#. Create the role with a *trust policy* that says who can assume it:

   - For ``AssumeRole``, allow the intended S3 identity to call
     ``sts:AssumeRole``.
   - For ``AssumeRoleWithWebIdentity``, first register the OIDC provider in RGW
     with its issuer URL, client ID and thumbprint. Allow that provider to use
     ``sts:AssumeRoleWithWebIdentity``, and restrict which identities can
     assume the role using token claims such as ``sub`` (the subject ID).

#. Add an inline *permissions policy* to the role that says what the temporary
   credentials can do. For a test, create two objects in a private bucket and
   grant ``s3:GetObject`` for only one of them.
#. Request credentials for the role. Pass the role identifier (ARN) returned
   when you created it. For ``AssumeRole``, sign the request with the allowed
   identity's S3 credentials. For ``AssumeRoleWithWebIdentity``, pass a token
   issued for the registered OIDC client. The web identity request does not
   require an existing S3 access key.

For example, to use ``AssumeRole`` with the AWS CLI, configure an ``rgw-iam``
profile with the role setup user's credentials and an ``rgw-caller`` profile
with the trusted S3 identity's credentials. Save the role's trust policy as
``trust-policy.json`` and its inline permissions policy as
``permissions-policy.json``. Replace the HTTPS endpoint before running the
commands.

.. code-block:: bash

   endpoint=https://rgw.example.com
   role_arn=$(aws iam create-role --profile rgw-iam --region us-east-1 \
       --endpoint-url "$endpoint" --role-name RGWReadTest \
       --assume-role-policy-document file://trust-policy.json --query Role.Arn --output text) &&
   aws iam put-role-policy --profile rgw-iam --region us-east-1 \
       --endpoint-url "$endpoint" --role-name RGWReadTest --policy-name ReadTestObject \
       --policy-document file://permissions-policy.json &&
   aws sts assume-role --profile rgw-caller --region us-east-1 \
       --endpoint-url "$endpoint" --role-arn "$role_arn" --role-session-name rgw-test \
       --query Credentials --output json

Verify S3 access
----------------

Configure your S3 client with all three values returned by STS: the temporary
access key ID, secret access key and session token. If you use environment
variables, these are ``AWS_ACCESS_KEY_ID``, ``AWS_SECRET_ACCESS_KEY`` and
``AWS_SESSION_TOKEN``. Make sure the client uses these values rather than your
usual S3 credentials.

With the test policy above, download each object in turn. The permitted object
should download successfully. For the other object, RGW should return
``AccessDenied``. Then try to assume the role with an S3 identity or OIDC
subject that the trust policy does not allow. RGW should reject the request
without issuing credentials.

Troubleshoot STS
----------------

- If STS works on only some gateways, check that all RGW instances have
  restarted and that ``rgw_s3_auth_use_sts`` is set to ``true`` for
  ``client.radosgw.gateway``. Check that the gateways use the same
  ``rgw_sts_key``. Keep the key out of shared configuration output.
- If a role request returns ``AccessDenied``, check that the role's trust
  policy allows the caller and the requested STS action.
- If web identity verification fails, check from each RGW host that the
  provider's discovery document and signing keys are reachable and that RGW
  trusts the provider's TLS certificate. Check that the token is current and
  that its issuer and audience match the registered provider and client ID.
- If STS issues credentials and S3 returns ``AccessDenied`` for an expected
  operation, check that the client is using all three unexpired credential
  values and that the role's permissions policy allows the operation on the
  requested resource.

.. _Ceph's RGW account setup: https://docs.ceph.com/en/tentacle/radosgw/account/#account-management
.. _Ceph's IAM authorization guide: https://docs.ceph.com/en/tentacle/radosgw/iam/#authorization
.. _Ceph's STS examples: https://docs.ceph.com/en/tentacle/radosgw/STS/#examples
