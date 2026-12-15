import { isMyGo } from 'mygo-runtime';
import {
  ExchangeConnectionConfig,
  ExchangeConnectionResult,
  ExchangeService,
} from '../../mygo';

export type ExchangeTestResult =
  | { ok: true; data: ExchangeConnectionResult }
  | { ok: false; message: string };

export async function testExchangeConnection(
  config: ExchangeConnectionConfig
): Promise<ExchangeTestResult> {
  if (!isMyGo()) {
    return { ok: false, message: '请在 Aura Mail 桌面壳中测试 Exchange 连接' };
  }
  try {
    return { ok: true, data: await ExchangeService.testConnection(config) };
  } catch (error) {
    return {
      ok: false,
      message: error instanceof Error ? error.message : 'Exchange 连接失败',
    };
  }
}
