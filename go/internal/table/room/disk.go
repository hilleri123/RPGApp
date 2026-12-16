package room

import "syscall"

// free — сколько байт осталось на диске. Переменная, чтобы тесты могли его «заполнить».
var free = func(dir string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return 0, err
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}
