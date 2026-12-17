// Configured per-million-token prices, never inferred provider billing.
import {DatabaseSync} from 'node:sqlite';import {chmodSync} from 'node:fs';import {randomUUID} from 'node:crypto';
export function estimateCost(pricing,usage,wireUsage,partial){
 if(!pricing||!usage||!wireUsage)return undefined;
 for(const key of ['inputTokens','outputTokens','cacheReadTokens','cacheWriteTokens'])if(!Number.isSafeInteger(usage[key])||usage[key]<0)return undefined;
 const amount=(usage.inputTokens*pricing.input+usage.outputTokens*pricing.output+usage.cacheReadTokens*pricing.cacheRead+usage.cacheWriteTokens*pricing.cacheWrite)/1e6;
 if(!Number.isFinite(amount))throw new Error('Configured model cost exceeds numeric bounds');
 return {amount,currency:pricing.currency,source:'configured-price-estimate',partial,pricing:{...pricing}};
}
export function recordCost(path,row){
 if(!row.cost)return;
 const db=new DatabaseSync(path);try{chmodSync(path,0o600);db.exec('PRAGMA busy_timeout=5000; PRAGMA journal_mode=WAL; CREATE TABLE IF NOT EXISTS calls(id TEXT PRIMARY KEY,created INTEGER NOT NULL,value TEXT NOT NULL)');
 db.exec('BEGIN IMMEDIATE');try{db.prepare('INSERT INTO calls VALUES(?,?,?)').run(randomUUID(),Date.now(),JSON.stringify(row));db.exec('DELETE FROM calls WHERE id IN (SELECT id FROM calls ORDER BY created DESC,id LIMIT -1 OFFSET 10000)');db.exec('COMMIT');}catch(e){db.exec('ROLLBACK');throw e;}
 }finally{db.close();}
}
