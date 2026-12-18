# fipsetup

This controller ensures that whenever a Node receives a floating IP assignment label, a setup Job is run. Similarly,
whenever the Node loses or changes its label, a tear down Job for the previous value is run. This teardown Job must
complete before any subsequent setup Jobs can begin, and vice versa.

The Jobs that are run target the Node with a fixed nodeSelector, and thus will schedule successfully on cordoned Nodes.

The address a setup Job configures does not survive a reboot. The Node's boot ID is recorded next to the setup annotation
(`<setupAnnotation>-boot-id`), and when it changes the setup Job is run again.

Jobs are created in the configured job namespace and are named `fip-<setup|teardown>-<address>-<hash of the Node name>`,
with the dots of the address replaced by dashes, for example `fip-setup-203-0-113-7-1a2b3c4d`.
