# The person has no access until they sign in to the Bridge with this address and accept.
# Changing role keeps the membership; changing email replaces it.
# Only an owner signed in to the Bridge can make someone an owner.
# Write the email in lower case; the API compares member emails case-insensitively.
# After removing an owner, revoke the API tokens they created (the Bridge, Settings → API Tokens).
resource "norkeel_organization_member" "ops" {
  email = "ops@example.com"
  role  = "admin"
}
