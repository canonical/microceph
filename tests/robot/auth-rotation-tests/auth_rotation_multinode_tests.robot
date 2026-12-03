*** Settings ***
Documentation    auth-rotation-tests (multi-node)
...    Verifies CephX key rotation of the shared RGW gateway credential in a
...    multi-member cluster: when a later member fails to activate the rotated
...    key after an earlier consumer already uses it, the failed member is not
...    stranded on the revoked credential, and after recovery the rotation
...    completes and the member freshly authenticates with the new key.
Resource        ../resources/microceph_harness.resource
Suite Setup     Auth Rotation Multinode Suite Setup
Suite Teardown  Teardown MicroCeph Environment
Test Tags       multi-node    auth    rotation    rgw    lxd    slow    integration

*** Keywords ***
Auth Rotation Multinode Suite Setup
    [Documentation]    Three-node cluster with an OSD and an RGW gateway on each
    ...    node, so the shared client.radosgw.gateway credential has one consumer
    ...    per member.
    Provision Multinode VM    microceph-auth-rotation-mn-vm    ${OUTER_VM_DISK}    public
    Bootstrap Head Node    public
    Join Worker Nodes To Cluster    public
    Add OSD To Node    node-wrk0
    Add OSD To Node    node-wrk1
    Add OSD To Node    node-wrk2
    Wait For OSD Count Head    3
    Enable RGW On Node    node-wrk0
    Enable RGW On Node    node-wrk1
    Enable RGW On Node    node-wrk2
    Wait For RGW On Head Node    3

Enable RGW On Node
    [Documentation]    Enables the RGW daemon on the specified inner container.
    [Arguments]    ${container}
    Run In Container    ${container}    microceph enable rgw    120

*** Test Cases ***
Test Gateway Rotation Later Member Failure And Recovery
    [Documentation]    Disables the gateway service on a non-coordinator member,
    ...    rotates the shared credential (the commit retires the old key while the
    ...    disabled member cannot reload), verifies the failed member holds the
    ...    committed key on disk rather than the revoked one, then recovers and
    ...    confirms fresh authentication from that member.
    [Tags]    auth    rotate    rgw    multi-node    recovery
    # The gateway credential before the rotation, for comparison.
    ${old_key}=    Exec In Container    node-wrk0    microceph.ceph    auth    get-key    client.radosgw.gateway    timeout=30    check=True

    # Simulate the later member being unable to reload its gateway: mask the
    # service's systemd unit so the 'snap restart --reload' during activation
    # fails (systemd refuses ALL operations on masked units, including reload).
    # The daemon endpoint stays up and the rgw process keeps running, so
    # staging (writing the keyring files) is unaffected — only the reload
    # fails. Two mechanisms that do NOT work for this: 'snap stop --disable'
    # (snapd's restart happily starts a disabled service again) and a plain
    # 'systemctl mask' (snapd's real unit file occupies /etc/systemd/system,
    # so the mask symlink conflicts) — hence the runtime mask, whose override
    # in /run/systemd/system takes precedence.
    Exec In Container    node-wrk2    systemctl    mask    --runtime    snap.microceph.rgw.service    timeout=60    check=True

    # Rotate the shared gateway credential: the commit retires the old key,
    # then activation fails on node-wrk2 — the run pauses blocked (exit 3).
    ${rotate_res}=    Run In Container Unchecked    node-wrk0    microceph auth rotate --client client.radosgw.gateway    300
    Should Be Equal As Integers    ${rotate_res.rc}    3
    Should Contain    ${rotate_res.stdout}    Rotation paused
    ${status_res}=    Run In Container And Check    node-wrk0    microceph auth status    30
    Should Contain    ${status_res.stdout}    State: blocked

    # Regression: staging completes for EVERY consumer before any activation,
    # so node-wrk2's keyring on disk already carries the committed key — it is
    # not left holding the revoked old one.
    ${committed_key}=    Exec In Container    node-wrk0    microceph.ceph    auth    get-key    client.radosgw.gateway    timeout=30    check=True
    Should Not Be Equal    ${committed_key.stdout.strip()}    ${old_key.stdout.strip()}
    ${staged_keyring}=    Run In Container And Check    node-wrk2    cat /var/snap/microceph/current/conf/ceph.client.radosgw.gateway.keyring    30
    Should Contain    ${staged_keyring.stdout}    ${committed_key.stdout.strip()}
    Should Not Contain    ${staged_keyring.stdout}    ${old_key.stdout.strip()}

    # Recover: unmask the member's gateway unit and re-run the rotation to
    # completion (the re-run's activation reloads the still-running rgw).
    Exec In Container    node-wrk2    systemctl    unmask    snap.microceph.rgw.service    timeout=60    check=True
    ${resume_res}=    Run In Container Unchecked    node-wrk0    microceph auth rotate --client client.radosgw.gateway    300
    Should Be Equal As Integers    ${resume_res.rc}    0
    Should Contain    ${resume_res.stdout}    Successfully rotated key for client.radosgw.gateway
    Wait For RGW On Head Node    3

    # Fresh authentication with the rotated credential from the non-coordinator
    # member itself: a new client session using only the on-disk keyring.
    ${fresh_auth}=    Run In Container Unchecked    node-wrk2    microceph.ceph --name client.radosgw.gateway --keyring /var/snap/microceph/current/conf/ceph.client.radosgw.gateway.keyring auth get client.radosgw.gateway    60
    Should Be Equal As Integers    ${fresh_auth.rc}    0
