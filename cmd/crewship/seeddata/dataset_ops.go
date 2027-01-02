package seeddata

const (
	OpsReceiver   = "order-confirmation"
	OpsWebhook    = "Order confirmation webhook"
	OpsAutomation = "Log order status changes"
)

// OpsReceiptDefinition runs entirely inside the routine engine. A delivery
// leaves a routine run with a receipt, without notifying external channels.
const OpsReceiptDefinition = `{"dsl_version":"1.0","name":"order-confirmation","agentless":true,"steps":[{"id":"receipt","type":"transform","transform":{"input":"{\"received\":true}","expression":".received"}}]}`

const DispatchReply = "Order confirmed."
const DispatchPrompt = "Draft the customer confirmation line. Reply with exactly this sentence and nothing else: Order confirmed."
