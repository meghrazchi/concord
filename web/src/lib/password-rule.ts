// The API accepts passwords of 12 to 128 characters (docs/API.md §9).
export const passwordMinLength = 12
export const passwordMaxLength = 128
export const passwordRule = `Use ${String(passwordMinLength)} to ${String(passwordMaxLength)} characters.`
