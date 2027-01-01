package main

import "context"

// legacyTenant is the tenant of calls with the old shared key, GROTZ_KEY.
const legacyTenant = "legacy"

type tenantKey struct{}

// withTenant records who was authenticated. Only the key check may call it.
func withTenant(ctx context.Context, tenant string) context.Context {
	return context.WithValue(ctx, tenantKey{}, tenant)
}

// tenantOf is the authenticated tenant of a call, or legacyTenant.
func tenantOf(ctx context.Context) string {
	if tenant, ok := ctx.Value(tenantKey{}).(string); ok {
		return tenant
	}
	return legacyTenant
}
