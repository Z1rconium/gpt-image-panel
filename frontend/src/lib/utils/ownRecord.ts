/** Read a string record without resolving Object.prototype properties. */
export function ownRecordValue(record: Record<string, string>, key: string): string | undefined {
  return Object.hasOwn(record, key) ? record[key] : undefined;
}
