package admincore

// The audit entries of changes that an administrator makes on a page of its
// module, or by approving a request of the support agent. Both are written under
// the same name.
const (
	AuditActionUserSocialClear            = "admin.user.social_platform.clear"
	AuditActionUserAuthorizedSocialDelete = "admin.user.authorized_social_platform.delete"
	AuditActionUserAllowCNMysekaiUpdate   = "admin.user.allow_cn_mysekai.update"
	AuditActionGameAccountBindingDelete   = "admin.game_account_binding.global.delete"
	AuditActionGameAccountBindingReassign = "admin.game_account_binding.global.reassign"
	AuditTargetTypeUser                   = "user"
	AuditTargetTypeGameAccount            = "game_account"
)
