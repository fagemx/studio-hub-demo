import { useCallback, useEffect, useRef, useState } from 'react';

// The ref acquires synchronously, before React commits a disabled button.
export function useMutationLocks() {
  const locks = useRef(new Set<string>());
  const [active, setActive] = useState(new Set<string>());
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);
  const acquire = useCallback((key: string) => {
    if (locks.current.has(key)) return false;
    locks.current.add(key);
    if (mounted.current) setActive(new Set(locks.current));
    return true;
  }, []);
  const release = useCallback((key: string) => {
    locks.current.delete(key);
    if (mounted.current) setActive(new Set(locks.current));
  }, []);
  return { acquire, release, isLocked: (key: string) => active.has(key) };
}
