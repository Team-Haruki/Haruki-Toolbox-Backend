function(ctx) {
  flow: ctx.flow.id,
  type: ctx.flow.type,
  return_to: std.get(ctx.flow, 'return_to', ''),
  method: std.get(ctx.flow, 'active', ''),
  aal: std.get(ctx.flow, 'requested_aal', ''),
  session: ctx.session.id,
  authenticated_at: ctx.session.authenticated_at,
  identity: ctx.identity.id,
}
