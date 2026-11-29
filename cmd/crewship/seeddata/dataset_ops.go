package seeddata

const (
	OpsReceiver   = "demo-dispatch-receipt"
	OpsWebhook    = "Demo · Dispatch receipt"
	OpsAutomation = "Demo · Record dispatch status changes"
)

// OpsReceiptDefinition runs entirely inside the routine engine. A delivery
// leaves a routine run with a receipt, without notifying external channels.
const OpsReceiptDefinition = `{"dsl_version":"1.0","name":"demo-dispatch-receipt","agentless":true,"steps":[{"id":"receipt","type":"transform","transform":{"input":"{\"received\":true}","expression":".received"}}]}`

const DispatchReply = "Dispatch receipt confirmed."
const DispatchPrompt = "Reply with exactly this sentence and nothing else: Dispatch receipt confirmed."
