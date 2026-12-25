// What Kratos tells the backend about a recovery before it signs anybody in.
// Only the origins come from the browser: the site whose page sent the code.
// Clients that are no browsers send none.
function(ctx) {
  flow_id: ctx.flow.id,
  identity_id: ctx.identity.id,
  email: ctx.identity.traits.email,
  origins: std.get(std.get(ctx, 'request_headers', {}), 'Origin', []),
}
