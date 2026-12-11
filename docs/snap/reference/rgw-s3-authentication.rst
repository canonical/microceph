.. meta::
   :description: LDAP authentication and STS role federation supported by the MicroCeph Tentacle S3 gateway.

.. _rgw-s3-authentication:

S3 authentication and role federation
=====================================

The standard MicroCeph Tentacle snap supports LDAP authentication and both
Security Token Service (STS) role APIs for S3. You can enable them together
in the Ceph Object Gateway (RGW). These settings do not change how users
sign in to SMB or how Ceph clients authenticate to the cluster.

.. list-table::
   :header-rows: 1
   :widths: 27 35 38

   * - Feature
     - What the client presents
     - What RGW provides
   * - LDAP authentication
     - A token containing the directory username and password.
     - S3 access as the directory user. RGW creates a corresponding S3 user
       record on the first successful login.
   * - STS ``AssumeRole``
     - A request signed with existing S3 credentials for an identity the role
       trusts.
     - A temporary access key, secret key and session token for that role.
   * - STS ``AssumeRoleWithWebIdentity``
     - A token from an OpenID Connect (OIDC) provider registered in RGW.
     - A temporary access key, secret key and session token for that role.

LDAP checks a user's credentials. It does not assign an IAM role or issue an
OIDC token. To use ``AssumeRoleWithWebIdentity`` for directory users, use an
OIDC provider that signs those users in against the directory and issues
OIDC tokens.

An Identity and Access Management (IAM) role has two kinds of policies:

- A *trust policy* determines who can assume the role.
- *Permissions policies* define what the resulting session can do.

The caller's own permissions do not carry over to the session. A session
policy can narrow the role's permissions but cannot grant additional access.
Applications send STS and S3 requests to the same RGW endpoint.

To configure these features, see :ref:`configure-rgw-ldap` and
:ref:`configure-rgw-sts`.
