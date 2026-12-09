*** Settings ***
Documentation    auth-rotation-tests
...    Verifies CephX authentication key rotation and cipher migration:
...    - Rotation to aes256k key type (CVE-2025-30156).
...    - Single-client rotation with --client.
...    - Unmanaged credential blocker detection.
...    - Auth status command formatting (text and JSON).
Resource        ../resources/microceph_harness.resource
Suite Setup     Auth Rotation Suite Setup
Suite Teardown  Teardown MicroCeph Environment
Test Tags       single-node    auth    rotation    lxd    integration

*** Keywords ***
Auth Rotation Suite Setup
    [Documentation]    Launch outer VM, install snap, bootstrap cluster with an OSD.
    Launch Outer Test VM    vm_name=microceph-auth-rotation-vm
    Copy Scripts To VM
    Copy Snap To VM
    Install Tools
    Install And Bootstrap MicroCeph
    Add Loop Device As OSD

Add Loop Device As OSD
    [Documentation]    Configures a loop-file OSD to ensure storage daemons are active.
    ...    Uses the loop,<size>,<count> shorthand: 'disk add' itself requires a
    ...    block device path and rejects plain backing files.
    Run In VM And Check    sudo microceph disk add loop,5G,1    120
    Wait For OSD Count    1

*** Test Cases ***
Test Initial Auth Status Reports Valid Ciphers
    [Documentation]    Verify 'microceph auth status' runs on a freshly bootstrapped cluster.
    [Tags]    auth    status
    ${json_status}=    Run In VM And Check    sudo microceph auth status --json    30
    Should Contain    ${json_status.stdout}    status
    ${text_status}=    Run In VM And Check    sudo microceph auth status    30
    Should Contain    ${text_status.stdout}    Status:

Test Single Client Rotation
    [Documentation]    Verify rotating a single client key via 'microceph auth rotate --client'.
    [Tags]    auth    rotate    client
    ${res}=    Run In VM And Check    sudo microceph auth rotate --client client.admin    120
    Should Contain    ${res.stdout}    Successfully rotated key for client.admin
    # Confirm admin commands still authenticate
    Run In VM And Check    sudo microceph.ceph status    30

Test Unmanaged Credential Blocker Detection
    [Documentation]    An unmanaged client whose cipher predates the rotation target
    ...    must be flagged as a blocker by 'microceph auth status' during rotation.
    ...    The blocked rotation must also fail with the distinct exit code 3 so
    ...    automation can tell it apart from success (0) and generic failures (1).
    [Tags]    auth    rotate    blocker
    # Recreate pre-migration cipher state: clusters installed on current Ceph
    # releases are born on aes256k (as 'Test Initial Auth Status' shows), so an
    # unmanaged client created now would already match the target and never
    # block. Relax the cipher policy, mint the unmanaged client on aes, and
    # reset client.admin to aes too (the next test needs the full run to pause
    # for it at the finish step).
    Run In VM And Check    sudo microceph.ceph config set mon mon_auth_allow_insecure_key true    30
    Run In VM And Check    sudo microceph.ceph mon set auth_allowed_ciphers aes,aes256k    30
    Run In VM And Check    sudo microceph.ceph mon set auth_preferred_cipher aes    30
    Run In VM And Check    sudo microceph.ceph auth get-or-create client.external-app mon 'allow r' osd 'allow r'    30
    Run In VM And Check    sudo microceph auth rotate --client client.admin --key-type aes    120
    Run In VM And Check    sudo microceph.ceph mon set auth_preferred_cipher aes256k    30
    # Run rotation targeting aes256k
    ${rotate_res}=    Run In VM    sudo microceph auth rotate --key-type aes256k    300
    # Rotation must pause at the blocker with the distinct blocked exit code
    Should Be Equal As Integers    ${rotate_res.rc}    3
    Should Contain    ${rotate_res.stdout}    Rotation paused: Unmanaged credentials must be rotated manually
    # Verify auth status reports blocked state and blocker description
    ${status_res}=    Run In VM And Check    sudo microceph auth status    30
    Should Contain    ${status_res.stdout}    Status: blocked
    Should Contain    ${status_res.stdout}    Blocker: Unmanaged credentials must be rotated manually
    # Clean up unmanaged client so subsequent tests can complete
    Run In VM And Check    sudo microceph.ceph auth del client.external-app    30

Test Resume Rotation To Completion
    [Documentation]    Re-running rotation after resolving the blocker resumes. The full
    ...    run pauses before disallowing insecure ciphers until client.admin is
    ...    rotated explicitly: the admin key is shared beyond the cluster (e.g.
    ...    MicroCloud's LXD via the ceph-conf interface) and is never rotated
    ...    automatically. The admin command itself resumes the paused run and
    ...    finishes the rotation.
    [Tags]    auth    rotate    resume
    # The pipeline pauses at the finish step because client.admin is still on aes
    ${res}=    Run In VM    sudo microceph auth rotate --key-type aes256k    300
    Should Be Equal As Integers    ${res.rc}    3
    Should Contain    ${res.stdout}    client.admin still uses cipher
    Should Contain    ${res.stdout}    microceph auth rotate --client client.admin
    # Rotate the admin key explicitly: the protected admin rotation runs and
    # the paused pipeline resumes, disallowing insecure ciphers and completing
    ${admin_res}=    Run In VM And Check    sudo microceph auth rotate --client client.admin    300
    Should Contain    ${admin_res.stdout}    Successfully rotated key for client.admin
    # Verify auth status reports all clients on aes256k
    ${status_res}=    Run In VM And Check    sudo microceph auth status    30
    Should Contain    ${status_res.stdout}    Status: All client aes256k
    # Cluster health must be operational
    Run In VM And Check    sudo microceph.ceph status    30
