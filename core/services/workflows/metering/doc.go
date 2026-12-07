/*
Metering tracks resource spends from capabilities across a workflow execution. A report is
generated per execution and emitted to beholder when the execution finishes; billing is
settled asynchronously from the emitted reports.

Dependencies:
- Beholder (provides: report tracking)

Each step in the report records the resource spends reported by a capability's nodes
(grouped and aggregated by spend unit). Reports always run in metering mode: no rate card
is available to the node, so no credit conversion or local balance accounting happens and
no spend limits are derived for capability invocations. Metering mode and the reason for
it are surfaced on every emitted report.
*/
package metering
