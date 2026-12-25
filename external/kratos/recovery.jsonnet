// What Kratos tells the backend about a recovery before it signs anybody in.
// All values are Kratos's own; nothing here comes from the browser.
function(ctx) {
  flow_id: ctx.flow.id,
  identity_id: ctx.identity.id,
  email: ctx.identity.traits.email,
}
