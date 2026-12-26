// What Kratos tells the backend after somebody has changed something in the
// settings. The URL of the hook names the method. The address is new if Kratos
// has it only since the change.
function(ctx) {
  identity_id: ctx.identity.id,
  session_id: ctx.session.id,
  email: ctx.identity.traits.email,
  changed_at: ctx.identity.updated_at,
  address_since: [address.created_at for address in std.get(ctx.identity, 'verifiable_addresses', [])],
}
