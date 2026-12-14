'use client';

import { WalletPanel } from '@/app/components/common/wallet/WalletPanel';

/**
 * Кошелёк DW: монеты по правилам и валюты, которые мастер добавил в сценарии.
 * Конвертер, переводы и журнал — общие, курсы приходят с сервера от плагина.
 */
export default function WalletDataEditor(props: React.ComponentProps<typeof WalletPanel>) {
  return <WalletPanel {...props} />;
}
