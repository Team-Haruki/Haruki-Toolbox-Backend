package harukibotneo

import "time"

const (
	// botMailDisplayName is the sender name of HarukiBot NEO code mail.
	botMailDisplayName = "Haruki Bot | 星云科技"

	verifyCodeTTL     = 10 * time.Minute
	verifyCodeLen     = 6
	maxVerifyAttempts = 5

	sendMailRateLimitWindow = 60 * time.Minute
	sendMailIPLimit         = 20
	sendMailTargetLimit     = 6
	sendMailPairLimit       = 3 // of the user to the recipient: nobody alone uses up what a QQ may get
	sendMailActorLimit      = 10

	registerRateLimitWindow = 10 * time.Minute
	registerActorLimit      = 5

	botIDMin     = 10000000
	botIDMax     = 99999999
	botIDRetries = 10

	credentialBytes = 32

	rateLimitLimitedByNone   = int64(0)
	rateLimitLimitedByIP     = int64(1)
	rateLimitLimitedByTarget = int64(2)
	rateLimitLimitedByActor  = int64(3)
	rateLimitLimitedByPair   = int64(4)

	// KEYS are the counters, ARGV their limits followed by the window. It
	// answers which counter is full, or 0 after counting on all of them.
	sendMailRateLimitScript = `
for i = 1, #KEYS do
  if tonumber(redis.call('GET', KEYS[i]) or '0') >= tonumber(ARGV[i]) then return i end
end
for i = 1, #KEYS do
  if redis.call('INCR', KEYS[i]) == 1 then redis.call('PEXPIRE', KEYS[i], ARGV[#KEYS + 1]) end
end
return 0
`

	sendMailRateLimitReleaseScript = `
for i=1,#KEYS do
  local current = redis.call('GET', KEYS[i])
  if current then
    local num = tonumber(current)
    if num == nil or num <= 1 then
      redis.call('DEL', KEYS[i])
    else
      redis.call('DECR', KEYS[i])
    end
  end
end
return 1
`
)
